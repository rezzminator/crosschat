package waker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/capture"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// The test's line mapper: {"op":"start","session":S} is a Start on host.
func startLine(raw []byte, host proc.Process) (registry.Event, bool, error) {
	var l struct{ Op, Session string }
	if err := json.Unmarshal(raw, &l); err != nil {
		return registry.Event{}, false, err
	}
	if l.Op != "start" {
		return registry.Event{}, false, fmt.Errorf("op %q", l.Op)
	}
	return registry.Event{Kind: registry.Start, Engine: "opencode", SessionID: l.Session, HostPID: host.PID, HostStart: host.Start}, true, nil
}

func TestWatchInjectsMailAndActsOnTheAck(t *testing.T) {
	capture.RegisterLine("opencode", startLine)
	ctx := context.Background()
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	host := self(t)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, reg, fakeEngine{name: "opencode"}, host, inR, outW) }()
	plugin := bufio.NewScanner(outR)
	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(inW, s+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	readInject := func() line {
		t.Helper()
		if !plugin.Scan() {
			t.Fatalf("no inject line: %v", plugin.Err())
		}
		var l line
		if err := json.Unmarshal(plugin.Bytes(), &l); err != nil {
			t.Fatalf("inject line %q: %v", plugin.Text(), err)
		}
		return l
	}

	send(`{"op":"start","session":"oc1"}`)
	send(`not json`) // logged, skipped
	var chat registry.Chat
	waitFor(t, "session oc1 recorded", func() bool {
		c, found, err := reg.BySession(ctx, "opencode", "oc1")
		chat = c
		return err == nil && found
	})
	first, err := reg.Send(ctx, chat, nil, "tester", "hello", false)
	if err != nil {
		t.Fatal(err)
	}
	got := readInject()
	want := line{Op: "inject", ID: 1, Session: "oc1", Text: "hello\n\n— crosschat message from a shell (tester); it has no reply address."}
	if got != want {
		t.Fatalf("inject = %+v; want %+v", got, want)
	}
	send(`{"op":"ack","id":1,"ok":true}`)
	waitFor(t, "first message delivered", func() bool {
		m, err := reg.Message(ctx, first)
		return err == nil && m.DeliveredAt != 0
	})

	second, err := reg.Send(ctx, chat, nil, "tester", "again", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readInject(); got.ID != 2 || got.Session != "oc1" {
		t.Fatalf("second inject = %+v; want id 2 for oc1", got)
	}
	send(`{"op":"ack","id":2,"ok":false,"error":"session busy"}`)
	var released registry.Message
	waitFor(t, "second message released", func() bool {
		m, err := reg.Message(ctx, second)
		released = m
		return err == nil && m.FailedReason != ""
	})
	if released.FailedReason != "inject 2 into session oc1: session busy" || released.DeliveredAt != 0 {
		t.Fatalf("released = %+v; want reason %q, undelivered", released, "inject 2 into session oc1: session busy")
	}

	go io.Copy(io.Discard, outR) // later injects of the released message go unread
	inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Watch = %v; want nil at end of input", err)
	}
	c, err := reg.Get(ctx, chat.ChatID)
	if err != nil || c.State != registry.StateEnded || c.EndReason != "exit" {
		t.Fatalf("chat after end of input = %+v, %v; want ended, reason exit", c, err)
	}
}

func TestInjectWithoutAnAckIsAnError(t *testing.T) {
	w := &watcher{out: io.Discard, acks: map[int64]chan line{}, timeout: 0}
	err := w.inject(context.Background(), registry.Chat{SessionID: "oc9"}, "x")
	if !errors.Is(err, terminal.ErrUnconfirmed) || err.Error() != "inject 1 into session oc9: sent, not confirmed: no ack in 0s" {
		t.Fatalf("inject without ack = %v; want sent, not confirmed: no ack in 0s", err)
	}
	cut, cancel := context.WithCancel(context.Background())
	cancel()
	w.timeout = time.Hour
	err = w.inject(cut, registry.Chat{SessionID: "oc9"}, "x")
	if !errors.Is(err, terminal.ErrUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("inject cancelled after the send = %v; want sent, not confirmed and cancelled", err)
	}
	if len(w.acks) != 0 {
		t.Fatalf("acks left waiting = %v; want none", w.acks)
	}
}

// ackWriter answers each line written to it with the ack ok/errText says.
type ackWriter struct {
	w       *watcher
	lines   []string
	ok      bool
	errText string
}

func (a *ackWriter) Write(p []byte) (int, error) {
	a.lines = append(a.lines, strings.TrimSuffix(string(p), "\n"))
	var l line
	if err := json.Unmarshal(p, &l); err != nil {
		return 0, err
	}
	go a.w.ack(line{Op: "ack", ID: l.ID, OK: a.ok, Error: a.errText, NoRoute: strings.HasPrefix(a.errText, "no_route"), Held: a.errText == "held", OtherSession: a.errText == "shows s2"})
	return len(p), nil
}

func TestWatcherWritesTunedInjectAndDoLines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     func(w *watcher) error
		ok      bool
		errText string
		line    string
		wantErr string
	}{
		{"inject tuned", func(w *watcher) error {
			return w.inject(context.Background(), registry.Chat{SessionID: "s1", Model: "anthropic/opus", Effort: "high"}, "hi")
		}, true, "", `{"op":"inject","id":1,"session":"s1","text":"hi","model":"anthropic/opus","variant":"high"}`, ""},
		{"inject model without provider is not sent", func(w *watcher) error {
			return w.inject(context.Background(), registry.Chat{SessionID: "s1", Model: "opus"}, "hi")
		}, true, "", `{"op":"inject","id":1,"session":"s1","text":"hi"}`, ""},
		{"do rename", func(w *watcher) error {
			return w.do(context.Background(), registry.Chat{SessionID: "s1"}, "rename", "Plan")
		}, true, "", `{"op":"do","id":1,"session":"s1","kind":"rename","arg":"Plan"}`, ""},
		{"do refused", func(w *watcher) error {
			return w.do(context.Background(), registry.Chat{SessionID: "s1"}, "stop", "")
		}, false, "no tui", `{"op":"do","id":1,"session":"s1","kind":"stop"}`, "do 1 into session s1: no tui"},
		{"do for a session the screen has left", func(w *watcher) error {
			return w.do(context.Background(), registry.Chat{SessionID: "s1"}, "stop", "")
		}, false, "shows s2", `{"op":"do","id":1,"session":"s1","kind":"stop"}`, "do 1 into session s1: " + engine.ErrOtherSession.Error() + ": shows s2"},
		{"do a command", func(w *watcher) error {
			return w.do(context.Background(), registry.Chat{SessionID: "s1"}, "command", "/compact")
		}, true, "", `{"op":"do","id":1,"session":"s1","kind":"command","arg":"/compact"}`, ""},
		{"do a command of the screen's own", func(w *watcher) error {
			return w.do(context.Background(), registry.Chat{SessionID: "s1"}, "command", "/new")
		}, false, "no_route: the screen's", `{"op":"do","id":1,"session":"s1","kind":"command","arg":"/new"}`, "opencode cannot run /new: no_route: the screen's"},
		{"do a command over a draft", func(w *watcher) error {
			return w.do(context.Background(), registry.Chat{SessionID: "s1"}, "command", "/new")
		}, false, "held", `{"op":"do","id":1,"session":"s1","kind":"command","arg":"/new"}`, engine.ErrInputHeld.Error()},
	} {
		w := &watcher{acks: map[int64]chan line{}, timeout: 2 * time.Second, engine: "opencode"}
		aw := &ackWriter{w: w, ok: tc.ok, errText: tc.errText}
		w.out = aw
		err := tc.run(w)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.wantErr || len(aw.lines) != 1 || aw.lines[0] != tc.line {
			t.Errorf("%s: error %q, lines %q; want error %q, line %q", tc.name, got, aw.lines, tc.wantErr, tc.line)
		}
	}
}

func TestReadLineDropsAnOversizedLineAndGoesOn(t *testing.T) {
	long := strings.Repeat("x", 40)
	r := bufio.NewReaderSize(strings.NewReader("a\n"+long+"\nbb\nlast"), 16)
	type step struct {
		line string
		err  error
	}
	want := []step{{"a", nil}, {"", errLineTooLong}, {"bb", nil}, {"last", nil}, {"", io.EOF}}
	for i, w := range want {
		got, err := readLine(r, 32)
		if string(got) != w.line || !errors.Is(err, w.err) || (w.err == nil && err != nil) {
			t.Fatalf("read %d = %q, %v; want %q, %v", i, got, err, w.line, w.err)
		}
	}
	// A line of exactly the limit is kept.
	r = bufio.NewReaderSize(strings.NewReader(strings.Repeat("y", 32)+"\n"), 16)
	if got, err := readLine(r, 32); err != nil || len(got) != 32 {
		t.Fatalf("line at the limit = %d bytes, %v; want 32, nil", len(got), err)
	}
	r = bufio.NewReaderSize(strings.NewReader(strings.Repeat("y", 33)+"\n"), 16)
	if _, err := readLine(r, 32); !errors.Is(err, errLineTooLong) {
		t.Fatalf("line one over the limit: %v; want errLineTooLong", err)
	}
}

// The whole way of a message into an omp chat, over the lines its extension writes and reads.
func TestWatchDeliversToAnOmpChatOnce(t *testing.T) {
	ctx := context.Background()
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, reg, engine.OMP{}, self(t), inR, outW) }()
	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(inW, s+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	var chat registry.Chat
	is := func(what string, cond func(registry.Chat) bool) {
		t.Helper()
		waitFor(t, what, func() bool {
			c, found, err := reg.BySession(ctx, "omp", "s1")
			chat = c
			return err == nil && found && cond(c)
		})
	}
	send(`{"op":"start","session":"s1","source":"startup","directory":"/work/pier"}`)
	send(`{"op":"busy","session":"s1"}`)
	is("the chat busy", func(c registry.Chat) bool { return c.State == registry.StateBusy })

	t.Setenv("PATH", t.TempDir()) // no crosschat there
	previous := engine.Self
	t.Cleanup(func() { engine.Self = previous })
	engine.Self = "/opt/crosschat"
	sender, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s-from", Name: "r2", NameSource: "user"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, chat, &sender, "r2", "hello", false)
	if err != nil {
		t.Fatal(err)
	}
	extension := bufio.NewScanner(outR)
	if !extension.Scan() { // a running turn takes it: omp steers it in
		t.Fatalf("no inject line: %v", extension.Err())
	}
	var l line
	if err := json.Unmarshal(extension.Bytes(), &l); err != nil || l.Op != "inject" || l.Session != "s1" || !strings.HasPrefix(l.Text, "hello\n") {
		t.Fatalf("inject line %q, %v; want hello into s1", extension.Text(), err)
	}
	if want := `To answer, run: /opt/crosschat call r2 "your answer"`; !strings.HasSuffix(l.Text, want) {
		t.Errorf("injected %q; want it to end with %q: omp's model has no call tool", l.Text, want)
	}
	if m, err := reg.Message(ctx, id); err != nil || m.ClaimedAt == 0 {
		t.Fatalf("message at the time of its injection = %+v, %v; want it claimed", m, err)
	}
	send(fmt.Sprintf(`{"op":"ack","id":%d,"ok":true}`, l.ID))
	waitFor(t, "the message delivered", func() bool {
		m, err := reg.Message(ctx, id)
		return err == nil && m.DeliveredAt != 0
	})
	send(`{"op":"prompt","session":"s1","text":"hello"}`)
	send(`{"op":"stop","session":"s1","answer":"hi"}`)
	is("the answer", func(c registry.Chat) bool { return c.LastAnswer == "hi" && c.State == registry.StateIdle })

	inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Watch = %v; want nil at end of input", err)
	}
	outW.Close()
	if extension.Scan() {
		t.Errorf("a second line to the extension: %q", extension.Text())
	}
	is("the chat ended", func(c registry.Chat) bool { return c.State == registry.StateEnded })
}
