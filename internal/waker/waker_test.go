package waker

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) {
	tick = 5 * time.Millisecond
	os.Exit(testjail.Run(m))
}

// fakeEngine is an engine whose Refresh reports a fixed event.
type fakeEngine struct {
	name    string
	refresh registry.Event
}

func (f fakeEngine) Name() string { return f.name }
func (f fakeEngine) Host([]proc.Process, string) (proc.Process, error) {
	return proc.Process{}, nil
}
func (f fakeEngine) Refresh(context.Context, registry.Chat) (registry.Event, error) {
	return f.refresh, nil
}
func (f fakeEngine) Wake(context.Context, registry.Chat, string) error { return nil }
func (f fakeEngine) Caller(context.Context, *registry.Registry, proc.Process, map[string]any, map[string]any) (*registry.Chat, error) {
	return nil, nil
}

// resumerEngine is a fakeEngine whose host resumes session.
type resumerEngine struct {
	fakeEngine
	session string
}

func (r resumerEngine) Resumed(proc.Process) string { return r.session }

// noPerform is a Perform for a test that queues no op.
func noPerform(_ context.Context, c registry.Chat, kind, _ string) error {
	return fmt.Errorf("unexpected op %s for chat %s", kind, c.ChatID)
}

func self(t *testing.T) proc.Process {
	t.Helper()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return proc.Process{PID: os.Getpid(), Start: start}
}

func openAt(t *testing.T, path string) *registry.Registry {
	t.Helper()
	r, err := registry.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// waitFor polls cond every 5 ms for at most 10 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 10s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The waker loop and a hook drain on another connection race for the same
// mail; every message reaches the chat exactly once.
func TestRunDeliversEachMessageExactlyOnceWhileAHookDrainRaces(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "crosschat.db")
	loopReg, hookReg := openAt(t, path), openAt(t, path)
	host := self(t)
	chat, err := loopReg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "racer", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	note := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		for _, part := range strings.Split(text, "\n-----\n") {
			seen = append(seen, strings.SplitN(part, "\n", 2)[0])
		}
	}
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- Run(ctx, loopReg, fakeEngine{name: "claude"}, host, func(_ context.Context, c registry.Chat, text string) error {
			if c.ChatID != chat.ChatID {
				return fmt.Errorf("inject into chat %s; want %s", c.ChatID, chat.ChatID)
			}
			note(text)
			return nil
		}, noPerform)
	}()
	const total = 200
	drainDone := make(chan error, 1)
	go func() {
		for ctx.Err() == nil {
			msgs, err := hookReg.Claim(ctx, chat.ChatID, registry.ByHook)
			if err != nil && ctx.Err() != nil {
				break
			}
			if err != nil {
				drainDone <- err
				return
			}
			for _, m := range msgs {
				note(m.Body)
				// A claimed message is marked even when the test ends mid-drain.
				if err := hookReg.Delivered(context.WithoutCancel(ctx), m.ID); err != nil {
					drainDone <- err
					return
				}
			}
		}
		drainDone <- nil
	}()
	want := make([]string, total)
	for i := range want {
		want[i] = fmt.Sprintf("msg-%03d", i)
		if _, err := loopReg.Send(ctx, chat, nil, "tester", want[i], false); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "every message delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) >= total
	})
	cancel()
	if err := <-drainDone; err != nil {
		t.Fatalf("hook drain: %v", err)
	}
	if err := <-loopDone; err != context.Canceled {
		t.Fatalf("Run = %v; want context.Canceled", err)
	}
	mu.Lock()
	defer mu.Unlock()
	sort.Strings(seen)
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Fatalf("delivered %d texts:\n%v\nwant each of msg-000..msg-%03d once", len(seen), seen, total-1)
	}
	if left, err := loopReg.Claim(context.Background(), chat.ChatID, registry.ByHook); err != nil || len(left) != 0 {
		t.Fatalf("undelivered after the race = %+v, %v; want none", left, err)
	}
}

// A host started to resume an ended chat gets that chat's queued mail before
// any hook announces the session.
func TestRunRecordsTheResumedSessionAndDeliversItsQueuedMail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "thread-1", HostPID: 1, HostStart: "an earlier host"})
	if err != nil {
		t.Fatal(err)
	}
	if chat, err = reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "codex", SessionID: "thread-1", Source: "exit"}); err != nil || chat.State != "ended" {
		t.Fatalf("end chat = %+v, %v; want state ended", chat, err)
	}
	if _, err := reg.Send(ctx, chat, nil, "tester", "queued while ended", false); err != nil {
		t.Fatal(err)
	}
	host := self(t)
	got := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, reg, resumerEngine{fakeEngine{name: "codex"}, "thread-1"}, host, func(_ context.Context, c registry.Chat, text string) error {
			got <- c.ChatID + "|" + c.State + "|" + strings.SplitN(text, "\n", 2)[0]
			return nil
		}, noPerform)
	}()
	select {
	case line := <-got:
		if want := chat.ChatID + "|idle|queued while ended"; line != want {
			t.Fatalf("injected %q; want %q", line, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("queued mail not injected within 10s of the resumed host's waker starting")
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("Run = %v; want context.Canceled", err)
	}
}

func TestPassRefreshesThenDeliversOrReleases(t *testing.T) {
	ctx := context.Background()
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	host := self(t)
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "p1", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	other, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "elsewhere", HostPID: host.PID + 1, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, chat, nil, "tester", "one", false)
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := reg.Send(ctx, other, nil, "tester", "not mine", false)
	if err != nil {
		t.Fatal(err)
	}
	eng := fakeEngine{name: "claude", refresh: registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "p1", Name: "renamed", NameSource: "user"}}
	refused := func(context.Context, registry.Chat, string) error { return fmt.Errorf("socket refused") }
	if err := Pass(ctx, reg, eng, host, refused, noPerform, true); err == nil || err.Error() != "socket refused" {
		t.Fatalf("Pass(refusing inject) = %v; want socket refused", err)
	}
	m, err := reg.Message(ctx, id)
	if err != nil || m.FailedReason != "socket refused" || m.ClaimedAt != 0 || m.DeliveredAt != 0 {
		t.Fatalf("refused message = %+v, %v; want released with reason socket refused", m, err)
	}
	if c, err := reg.Get(ctx, chat.ChatID); err != nil || c.Name != "renamed" {
		t.Fatalf("chat after refresh = %+v, %v; want name renamed", c, err)
	}
	var got []string
	if err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, func(_ context.Context, c registry.Chat, text string) error {
		got = append(got, c.SessionID+": "+text)
		return nil
	}, noPerform, false); err != nil {
		t.Fatal(err)
	}
	want := "p1: one\n\n— crosschat message from a shell (tester); it has no reply address."
	if len(got) != 1 || got[0] != want {
		t.Fatalf("injected %q; want [%q]", got, want)
	}
	if m, err := reg.Message(ctx, id); err != nil || m.DeliveredAt == 0 {
		t.Fatalf("message after inject = %+v, %v; want delivered", m, err)
	}
	// A terminal that took the prompt and never answered may have typed it: sent once, never again.
	doubted, err := reg.Send(ctx, chat, nil, "tester", "two", false)
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	for range 2 {
		if err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error {
			sent++
			return fmt.Errorf("wake: %w", terminal.ErrUnconfirmed)
		}, noPerform, false); err != nil {
			t.Fatal(err)
		}
	}
	if m, err := reg.Message(ctx, doubted); err != nil || sent != 1 || m.DeliveredAt == 0 || m.FailedReason != "wake: sent, not confirmed" {
		t.Fatalf("unconfirmed message sent %d times = %+v, %v; want once, delivered with the doubt noted", sent, m, err)
	}
	if m, err := reg.Message(ctx, elsewhere); err != nil || m.ClaimedAt != 0 || m.DeliveredAt != 0 || m.Attempts != 0 {
		t.Fatalf("other host's message = %+v, %v; want untouched", m, err)
	}
}

func TestPassPerformsOpsInterruptsFiresSchedulesAndLeavesHeadlessMail(t *testing.T) {
	ctx := context.Background()
	defer func(w, p time.Duration) { interruptWait, interruptPoll = w, p }(interruptWait, interruptPoll)
	interruptWait, interruptPoll = 200*time.Millisecond, 10*time.Millisecond
	for _, row := range []struct {
		name        string
		performErr  error
		wantPerform string
		wantNote    string
		eventIdle   bool // the engine reports idle through an event line, not Refresh
	}{
		{"interrupted", nil, "interrupt,rename x", "", false},
		{"idle recorded by the engine's own event", nil, "interrupt,rename x", "", true},
		{"no route", fmt.Errorf("no route"), "interrupt,rename x", "not interrupted: no route; no terminal: \"\"", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
			host := self(t)
			pane, err := reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "claude", SessionID: "pane", HostPID: host.PID, HostStart: host.Start})
			if err != nil {
				t.Fatal(err)
			}
			headless, err := reg.Mint(ctx, registry.Chat{Engine: "claude", Hosting: registry.HostingHeadless})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "claude", SessionID: "hl", ChatID: headless.ChatID, HostPID: host.PID, HostStart: host.Start}); err != nil {
				t.Fatal(err)
			}
			urgent, err := reg.Post(ctx, registry.Mail{To: pane, FromLabel: "tester", Body: "stop that", Interrupt: true})
			if err != nil {
				t.Fatal(err)
			}
			kept, err := reg.Post(ctx, registry.Mail{To: headless, FromLabel: "tester", Body: "for the runner"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: pane.ChatID, Body: "tick", NextAt: 1}); err != nil {
				t.Fatal(err)
			}
			var performed []string
			perform := func(_ context.Context, c registry.Chat, kind, arg string) error {
				performed = append(performed, strings.TrimSpace(kind+" "+arg))
				if kind == "interrupt" {
					if row.eventIdle {
						if _, err := reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: "claude", SessionID: "pane"}); err != nil {
							return err
						}
					}
					return row.performErr
				}
				return nil
			}
			asked := make(chan error, 1)
			go func() { asked <- reg.Ask(ctx, pane.ChatID, "rename", "x") }()
			eng := fakeEngine{name: "claude", refresh: registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "pane", State: registry.StateIdle}}
			if row.eventIdle {
				eng.refresh = registry.Event{}
			}
			var injected []string
			inject := func(_ context.Context, c registry.Chat, text string) error {
				injected = append(injected, c.SessionID+": "+strings.ReplaceAll(text, "\n", " "))
				return nil
			}
			var askErr error
			waitFor(t, "the rename op answered", func() bool {
				if err := Pass(ctx, reg, eng, host, inject, perform, false); err != nil {
					t.Fatal(err)
				}
				select {
				case askErr = <-asked:
					return true
				default:
					return false
				}
			})
			if askErr != nil {
				t.Fatalf("Ask(rename) = %v; want nil", askErr)
			}
			slices.Sort(performed)
			if got := strings.Join(performed, ","); got != row.wantPerform {
				t.Fatalf("performed %q; want %q", got, row.wantPerform)
			}
			want := "pane: stop that  — crosschat message from a shell (tester); it has no reply address. ----- tick  — crosschat message from a shell (schedule #1); it has no reply address."
			if len(injected) != 1 || injected[0] != want {
				t.Fatalf("injected %q; want [%q]", injected, want)
			}
			if m, err := reg.Message(ctx, urgent); err != nil || m.DeliveredAt == 0 || m.FailedReason != row.wantNote {
				t.Fatalf("interrupt row = delivered %d note %q, %v; want delivered, note %q", m.DeliveredAt, m.FailedReason, err, row.wantNote)
			}
			if m, err := reg.Message(ctx, kept); err != nil || m.ClaimedAt != 0 || m.DeliveredAt != 0 {
				t.Fatalf("headless chat's message = %+v, %v; want untouched", m, err)
			}
		})
	}
}

func TestInterruptReadsTheChatAgainBeforeJudgingItIdle(t *testing.T) {
	ctx := context.Background()
	defer func(w, p time.Duration) { interruptWait, interruptPoll = w, p }(interruptWait, interruptPoll)
	interruptWait, interruptPoll = 200*time.Millisecond, 10*time.Millisecond
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	host := self(t)
	stale, err := reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: "claude", SessionID: "pane", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	if stale.State != registry.StateIdle {
		t.Fatalf("snapshot state %q; want idle", stale.State)
	}
	// A turn starts after the pass read the chat.
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "claude", SessionID: "pane", HostPID: host.PID, HostStart: host.Start}); err != nil {
		t.Fatal(err)
	}
	var performed []string
	perform := func(_ context.Context, _ registry.Chat, kind, _ string) error {
		performed = append(performed, kind)
		_, err := reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: "claude", SessionID: "pane"})
		return err
	}
	why := interrupt(ctx, reg, fakeEngine{name: "claude"}, stale, perform)
	if why != "" || strings.Join(performed, ",") != "interrupt" {
		t.Fatalf("interrupt = %q, performed %q; want \"\", [interrupt]", why, performed)
	}
}

// paneBackend is a pane that shows screen and records what is typed.
type paneBackend struct {
	terminal.Backend // every other act panics
	screen           string
	err              error
	typed            *[]string
}

func (b paneBackend) Capture(context.Context, terminal.Ref, int) (string, error) {
	return b.screen, nil
}
func (b paneBackend) Prompt(_ context.Context, _ terminal.Ref, text string) error {
	*b.typed = append(*b.typed, text)
	return b.err
}

// inputEngine is a fakeEngine whose screen is its input's text.
type inputEngine struct{ fakeEngine }

func (inputEngine) Input(screen string) (string, bool) { return screen, true }

func TestDeliverTypesACommandIntoTheChatsOwnInput(t *testing.T) {
	ctx := context.Background()
	defer func(f func(terminal.Ref, proc.Process) (terminal.Backend, error)) { registry.TerminalFor = f }(registry.TerminalFor)
	host := self(t)
	for _, row := range []struct {
		name, terminal, screen string
		err                    error
		typed                  []string
		delivered              bool
		attempts               int
		reason                 string
	}{
		{"typed bare", "tmux:/s:%1", "", nil, []string{"/compact keep the plan"}, true, 1, ""},
		{"unconfirmed", "tmux:/s:%2", "", terminal.ErrUnconfirmed, []string{"/compact keep the plan"}, true, 1, "sent, not confirmed"},
		{"a draft", "tmux:/s:%3", "half a", nil, nil, false, 0, engine.ErrInputHeld.Error()},
		{"no terminal", "", "", nil, nil, false, 1, `a command is typed into the chat's own terminal: no terminal: ""`},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
			c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start, Terminal: row.terminal})
			if err != nil {
				t.Fatal(err)
			}
			id, err := reg.Send(ctx, c, nil, "tester", "/compact keep the plan", false)
			if err != nil {
				t.Fatal(err)
			}
			var typed []string
			registry.TerminalFor = func(ref terminal.Ref, owner proc.Process) (terminal.Backend, error) {
				if ref == "" || owner.PID != host.PID || owner.Start != host.Start {
					return terminal.For(ref, owner)
				}
				return paneBackend{screen: row.screen, err: row.err, typed: &typed}, nil
			}
			inject := func(context.Context, registry.Chat, string) error { return fmt.Errorf("injected a command") }
			err = Pass(ctx, reg, inputEngine{fakeEngine{name: "claude"}}, host, inject, noPerform, false)
			if (err != nil) != (row.terminal == "") {
				t.Fatalf("Pass = %v", err)
			}
			m, err := reg.Message(ctx, id)
			if err != nil || !slices.Equal(typed, row.typed) || (m.DeliveredAt != 0) != row.delivered || m.ClaimedAt != 0 != row.delivered || m.Attempts != row.attempts || m.FailedReason != row.reason {
				t.Fatalf("typed %q, message %+v, %v; want %q, delivered %v, attempts %d, reason %q", typed, m, err, row.typed, row.delivered, row.attempts, row.reason)
			}
		})
	}
}

func TestAnAnswerGivenDuringTheInjectionComesAfterTheDelivery(t *testing.T) {
	ctx := context.Background()
	host := self(t)
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, c, nil, "tester", "hi", false)
	if err != nil {
		t.Fatal(err)
	}
	inject := func(context.Context, registry.Chat, string) error {
		began := time.Now().UnixMilli()
		waitFor(t, "the clock to move on", func() bool { return time.Now().UnixMilli() > began })
		for _, e := range []registry.Event{{Kind: registry.Prompt, Prompt: "hi"}, {Kind: registry.Stop, Answer: "yes"}} {
			e.Engine, e.SessionID, e.HostPID, e.HostStart = "claude", "s", host.PID, host.Start
			if _, err := reg.Record(ctx, e); err != nil {
				return err
			}
		}
		return nil
	}
	if err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, inject, noPerform, false); err != nil {
		t.Fatal(err)
	}
	m, err := reg.Message(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if c, err = reg.Get(ctx, c.ChatID); err != nil {
		t.Fatal(err)
	}
	if m.DeliveredAt == 0 || c.LastAnswer != "yes" || c.LastAnswerAt <= m.DeliveredAt {
		t.Fatalf("delivered at %d, answer %q at %d; want the answer later than its question", m.DeliveredAt, c.LastAnswer, c.LastAnswerAt)
	}
}

// sharerEngine is a fakeEngine whose host is a server its chats share.
type sharerEngine struct{ fakeEngine }

func (sharerEngine) SharedServer(proc.Process) bool { return true }

// screen is a live process of a chat, one per call.
func screen(t *testing.T) proc.Process {
	t.Helper()
	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	start, err := proc.Start(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return proc.Process{PID: cmd.Process.Pid, Start: start}
}

// A server chats share holds one adapter for all of them, so it takes the
// mail of every chat of its home that no other adapter serves.
func TestPassServesEveryChatOfASharedServersHome(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	other := screen(t)
	rows := []struct {
		name    string
		edit    func(*registry.Event)
		adapter proc.Process
		served  bool
	}{
		{"on its own screen", func(*registry.Event) {}, proc.Process{}, true},
		{"screen not found yet", func(e *registry.Event) { e.HostPID, e.HostStart = 0, "" }, proc.Process{}, true},
		{"its adapter died", func(*registry.Event) {}, proc.Process{PID: other.PID, Start: "0"}, true},
		{"served already", func(*registry.Event) {}, other, false},
		{"another home", func(e *registry.Event) { e.Home = "/invented/home" }, proc.Process{}, false},
		{"another engine", func(e *registry.Event) { e.Engine = "opencode" }, proc.Process{}, false},
	}
	chats := map[string]registry.Chat{}
	for i, row := range rows {
		p := screen(t)
		e := registry.Event{Kind: registry.Start, Engine: "codex", SessionID: fmt.Sprintf("s%d", i), Home: home, HostPID: p.PID, HostStart: p.Start}
		row.edit(&e)
		c, err := reg.Record(ctx, e)
		if err == nil && row.adapter.PID != 0 {
			err = reg.Load(ctx, e.Engine, p, row.adapter)
		}
		if err == nil {
			_, err = reg.Send(ctx, c, nil, "tester", "hello", false)
		}
		if err != nil {
			t.Fatal(err)
		}
		chats[row.name] = c
	}
	took := map[string]int{}
	for range 2 { // the second pass serves the chats the first took over
		if err := Pass(ctx, reg, sharerEngine{fakeEngine{name: "codex"}}, self(t), func(_ context.Context, c registry.Chat, _ string) error {
			took[c.ChatID]++
			_, err := reg.Send(ctx, c, nil, "tester", "again", false)
			return err
		}, noPerform, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range rows {
		c, want := chats[row.name], 0
		if row.served {
			want = 2
		}
		if took[c.ChatID] != want {
			t.Errorf("%s: %d messages taken; want %d", row.name, took[c.ChatID], want)
		}
		if unjoined, err := reg.Unjoined(ctx, c); err != nil || unjoined != (row.adapter.Start != other.Start && !row.served) {
			t.Errorf("%s: unjoined = %v, %v", row.name, unjoined, err)
		}
	}
}

// An interrupted chat is idle when its mail goes in: an answer given during the injection is later than it.
func TestAnAnswerAfterAnInterruptComesAfterTheDelivery(t *testing.T) {
	ctx := context.Background()
	host := self(t)
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	record := func(e registry.Event) (registry.Chat, error) {
		e.Engine, e.SessionID, e.HostPID, e.HostStart = "claude", "s", host.PID, host.Start
		return reg.Record(ctx, e)
	}
	c, err := record(registry.Event{Kind: registry.Prompt, Prompt: "long work"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Post(ctx, registry.Mail{To: c, FromLabel: "tester", Body: "hi", Interrupt: true})
	if err != nil {
		t.Fatal(err)
	}
	stop := func(context.Context, registry.Chat, string, string) error {
		_, err := record(registry.Event{Kind: registry.Stop, Answer: "stopped"})
		return err
	}
	inject := func(context.Context, registry.Chat, string) error {
		began := time.Now().UnixMilli()
		waitFor(t, "the clock to move on", func() bool { return time.Now().UnixMilli() > began })
		if _, err := record(registry.Event{Kind: registry.Prompt, Prompt: "hi"}); err != nil {
			return err
		}
		_, err := record(registry.Event{Kind: registry.Stop, Answer: "yes"})
		return err
	}
	if err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, inject, stop, false); err != nil {
		t.Fatal(err)
	}
	m, err := reg.Message(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if c, err = reg.Get(ctx, c.ChatID); err != nil {
		t.Fatal(err)
	}
	if m.DeliveredAt == 0 || c.LastAnswer != "yes" || c.LastAnswerAt <= m.DeliveredAt {
		t.Fatalf("delivered at %d, answer %q at %d; want the answer later than its question", m.DeliveredAt, c.LastAnswer, c.LastAnswerAt)
	}
}

// One chat whose adapter cannot be read keeps only its own mail waiting.
func TestPassOfASharedServerServesPastAChatItCannotRead(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	path := filepath.Join(t.TempDir(), "crosschat.db")
	reg := openAt(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ids []int64
	for _, session := range []string{"broken", "fine"} {
		p := screen(t)
		c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: session, Home: home, HostPID: p.PID, HostStart: p.Start})
		if err != nil {
			t.Fatal(err)
		}
		if session == "broken" {
			if _, err := db.Exec("INSERT INTO adapter(engine, host_pid, host_start, pid, start) VALUES ('codex', ?, ?, 'no number', '')", p.PID, p.Start); err != nil {
				t.Fatal(err)
			}
		}
		id, err := reg.Send(ctx, c, nil, "tester", "hi", false)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	inject := func(context.Context, registry.Chat, string) error { return nil }
	err = Pass(ctx, reg, sharerEngine{fakeEngine{name: "codex"}}, self(t), inject, noPerform, false)
	if err == nil || !strings.Contains(err.Error(), "read the adapter of codex process") {
		t.Errorf("Pass = %v; want the unreadable adapter named", err)
	}
	broken, berr := reg.Message(ctx, ids[0])
	fine, ferr := reg.Message(ctx, ids[1])
	if berr != nil || ferr != nil || broken.DeliveredAt != 0 || fine.DeliveredAt == 0 {
		t.Fatalf("broken %+v %v, fine %+v %v; want the fine chat's mail delivered alone", broken, berr, fine, ferr)
	}
}
