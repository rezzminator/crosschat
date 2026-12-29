package waker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "thread-1", HostPID: 1, HostStart: "an earlier host", Terminal: "tmux:/work/old.sock:%0"})
	if err != nil {
		t.Fatal(err)
	}
	if chat, err = reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "codex", SessionID: "thread-1", Source: "exit"}); err != nil || chat.State != "ended" {
		t.Fatalf("end chat = %+v, %v; want state ended", chat, err)
	}
	if _, err := reg.Send(ctx, chat, nil, "tester", "queued while ended", false); err != nil {
		t.Fatal(err)
	}
	resumed := exec.Command(testjail.Unrestricted(t, "/bin/sleep"), "600")
	resumed.Env = []string{"PATH=" + os.Getenv("PATH"), "TMUX=/work/new.sock,1,0", "TMUX_PANE=%7"}
	if err := resumed.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resumed.Process.Kill(); _ = resumed.Wait() }()
	start, err := proc.Start(resumed.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	host := proc.Process{PID: resumed.Process.Pid, Start: start}
	// Linux shows no environment for a moment while a program is loaded.
	waitFor(t, "the resumed process to show its environment", func() bool { env, err := proc.Env(host.PID); return err == nil && env["TMUX_PANE"] == "%7" })
	got := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, reg, resumerEngine{fakeEngine{name: "codex"}, "thread-1"}, host, func(_ context.Context, c registry.Chat, text string) error {
			got <- c.ChatID + "|" + c.State + "|" + c.Terminal + "|" + strings.SplitN(text, "\n", 2)[0]
			return nil
		}, noPerform)
	}()
	select {
	case line := <-got:
		if want := chat.ChatID + "|idle|tmux:/work/new.sock:%7|queued while ended"; line != want {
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
	if _, err := Pass(ctx, reg, eng, host, refused, noPerform, true); err == nil || err.Error() != "socket refused" {
		t.Fatalf("Pass(refusing inject) = %v; want socket refused", err)
	}
	m, err := reg.Message(ctx, id)
	if err != nil || m.FailedReason != "socket refused" || m.ClaimedAt != 0 || m.DeliveredAt != 0 {
		t.Fatalf("refused message = %+v, %v; want released with reason socket refused", m, err)
	}
	if c, err := reg.Get(ctx, chat.ChatID); err != nil || c.Name != "renamed" {
		t.Fatalf("chat after refresh = %+v, %v; want name renamed", c, err)
	}
	// A wake cut by its own cancel still gives the message back.
	cut, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := Pass(cut, reg, eng, host, func(context.Context, registry.Chat, string) error {
		cancel()
		return errors.New("cut")
	}, noPerform, false); err == nil {
		t.Fatal("Pass(cancelled inject) = nil; want an error")
	}
	if m, err := reg.Message(ctx, id); err != nil || m.ClaimedAt != 0 || m.FailedReason != "cut" {
		t.Fatalf("message of a cancelled wake = %+v, %v; want released with reason cut", m, err)
	}
	var got []string
	if _, err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, func(_ context.Context, c registry.Chat, text string) error {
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
		if _, err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error {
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
				if _, err := Pass(ctx, reg, eng, host, inject, perform, false); err != nil {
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

// A chat whose host process is unknown, as on Codex's shared server, is still
// asked what it does.
func TestRefreshRecordsAChatWithNoHostProcess(t *testing.T) {
	ctx := context.Background()
	reg := openAt(t, filepath.Join(t.TempDir(), "crosschat.db"))
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "codex", SessionID: "shared"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Refresh(ctx, reg, fakeEngine{name: "codex", refresh: registry.Event{Kind: registry.Stop, Engine: "codex", SessionID: "shared"}}, c)
	if err != nil || c.State != registry.StateBusy || got.State != registry.StateIdle {
		t.Fatalf("Refresh of a %q chat = %q, %v; want busy made idle", c.State, got.State, err)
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

func TestDeliverRunsACommandInTheEngineElseTypesIt(t *testing.T) {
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
		{"run by the engine", "tmux:/s:%4", "half a", nil, nil, true, 1, ""},
		{"run by the engine, unanswered", "tmux:/s:%5", "", nil, nil, true, 1, "run: sent, not confirmed"},
		{"failed in the engine", "tmux:/s:%6", "", nil, nil, false, 1, "the engine is down"},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			reg := openAt(t, filepath.Join(dir, "crosschat.db"))
			// a pane of this run alone: engine remembers what each pane's input held
			c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start, Terminal: strings.Replace(row.terminal, "/s", dir, 1)})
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
			perform := func(_ context.Context, _ registry.Chat, kind, arg string) error {
				if kind != "command" || arg != "/compact keep the plan" {
					return fmt.Errorf("performed %s %q", kind, arg)
				}
				switch row.name {
				case "run by the engine":
					return nil
				case "run by the engine, unanswered":
					return fmt.Errorf("run: %w", terminal.ErrUnconfirmed)
				case "failed in the engine":
					return errors.New("the engine is down")
				}
				return &engine.ErrNoRoute{Engine: "claude", What: "run " + arg, Why: "typed only"}
			}
			_, err = Pass(ctx, reg, inputEngine{fakeEngine{name: "claude"}}, host, inject, perform, false)
			if (err != nil) != (!row.delivered && row.attempts == 1) {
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
	if _, err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, inject, noPerform, false); err != nil {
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
		if _, err := Pass(ctx, reg, sharerEngine{fakeEngine{name: "codex"}}, self(t), func(_ context.Context, c registry.Chat, _ string) error {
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
	if _, err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, inject, stop, false); err != nil {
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
	_, err = Pass(ctx, reg, sharerEngine{fakeEngine{name: "codex"}}, self(t), inject, noPerform, false)
	if err == nil || !strings.Contains(err.Error(), "read the adapter of codex process") {
		t.Errorf("Pass = %v; want the unreadable adapter named", err)
	}
	broken, berr := reg.Message(ctx, ids[0])
	fine, ferr := reg.Message(ctx, ids[1])
	if berr != nil || ferr != nil || broken.DeliveredAt != 0 || fine.DeliveredAt == 0 {
		t.Fatalf("broken %+v %v, fine %+v %v; want the fine chat's mail delivered alone", broken, berr, fine, ferr)
	}
}

// The bell is answered at once however long the loop rests; mail no bell tells
// of is found by the look at the end of the rest, by the database's change.
func TestRunTakesMailOnTheBellAndAtTheEndOfItsRest(t *testing.T) {
	defer func(r, e time.Duration) { rest, refreshEvery = r, e }(rest, refreshEvery)
	refreshEvery = time.Hour
	for _, row := range []struct {
		name string
		rest time.Duration
		rung bool
	}{{"rung", time.Hour, true}, {"never rung", 20 * time.Millisecond, false}} {
		t.Run(row.name, func(t *testing.T) {
			rest = row.rest
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
			chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- Run(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error { return nil }, noPerform)
			}()
			waitFor(t, "the waker recorded as the adapter", func() bool {
				a, err := reg.Adapter(ctx, "claude", host)
				return err == nil && a.PID == host.PID
			})
			if !row.rung { // the bell goes to a process that is gone
				if err := reg.Load(ctx, "claude", host, proc.Process{PID: host.PID, Start: host.Start + "1"}); err != nil {
					t.Fatal(err)
				}
			}
			// The first can fall into the loop's first pass; the others find it at rest.
			for i := range 4 {
				id, err := reg.Send(ctx, chat, nil, "tester", fmt.Sprint("message ", i), false)
				if err != nil {
					t.Fatal(err)
				}
				waitFor(t, fmt.Sprintf("message %d delivered", i), func() bool {
					m, err := reg.Message(ctx, id)
					return err == nil && m.DeliveredAt != 0
				})
			}
			cancel()
			if err := <-done; err != context.Canceled {
				t.Fatalf("Run = %v; want context.Canceled", err)
			}
		})
	}
}

// A waker told to stop while a message goes in still marks it: released, it
// would go in twice.
func TestAStoppedWakerMarksTheMessageItHadPutIn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, chat, nil, "tester", "hello", false)
	if err != nil {
		t.Fatal(err)
	}
	err = Run(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error {
		cancel()
		return nil
	}, noPerform)
	if err != context.Canceled {
		t.Fatalf("Run = %v; want context.Canceled", err)
	}
	if m, err := reg.Message(context.Background(), id); err != nil || m.DeliveredAt == 0 {
		t.Fatalf("message put in as the waker stopped = %+v, %v; want delivered", m, err)
	}
}

// passCounter counts the loop's looks: each asks whether its server is shared.
type passCounter struct {
	fakeEngine
	passes *atomic.Int64
}

func (c passCounter) SharedServer(proc.Process) bool { c.passes.Add(1); return false }

// The bell alone is a reason to look: no file's time decides whether it counts.
func TestRunLooksOnTheBellWithNothingWritten(t *testing.T) {
	defer func(r, e time.Duration) { rest, refreshEvery = r, e }(rest, refreshEvery)
	rest, refreshEvery = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
	eng := passCounter{fakeEngine{name: "claude"}, new(atomic.Int64)}
	done := make(chan error, 1)
	go func() { done <- Run(ctx, reg, eng, host, eng.Wake, noPerform) }()
	for looks := range int64(3) {
		waitFor(t, fmt.Sprintf("look %d", looks+1), func() bool { return eng.passes.Load() > looks })
		if err := proc.Signal(host.PID, host.Start, registry.Bell); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("Run = %v; want context.Canceled", err)
	}
}

// A schedule is fired when it is due, with nothing written and no bell then.
func TestRunFiresAScheduleWhenItIsDue(t *testing.T) {
	defer func(r, e time.Duration) { rest, refreshEvery = r, e }(rest, refreshEvery)
	rest, refreshEvery = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(400 * time.Millisecond)
	if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: chat.ChatID, Body: "due", NextAt: due.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	put := make(chan time.Time, 1)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error {
			put <- time.Now()
			return nil
		}, noPerform)
	}()
	select {
	case at := <-put:
		if at.UnixMilli() < due.UnixMilli() {
			t.Errorf("fired %v before it was due", due.Sub(at))
		}
	case <-time.After(10 * time.Second):
		t.Error("not fired within 10s")
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("Run = %v; want context.Canceled", err)
	}
}

func TestPassSaysHowLongTheLoopMayRest(t *testing.T) {
	defer func(d time.Duration) { refreshEvery = d }(refreshEvery)
	refreshEvery = time.Hour
	ctx := context.Background()
	for _, row := range []struct {
		name   string
		inject error
		mail   bool
		passes int
		due    time.Duration // of a schedule from now, 0 for none
		want   time.Duration // to the minute, a tick exactly
	}{
		{"nothing waits", nil, false, 1, 0, time.Hour},
		{"mail went in", nil, true, 1, 0, time.Hour},
		{"mail waits for a free input", engine.ErrInputHeld, true, 1, 0, tick},
		{"mail refused, tried again", errors.New("refused"), true, registry.WakeAttempts - 1, 0, tick},
		{"mail refused for good", errors.New("refused"), true, registry.WakeAttempts, 0, time.Hour},
		{"a schedule before the next refresh", nil, false, 1, 30 * time.Minute, 30 * time.Minute},
		{"a schedule after the next refresh", nil, false, 1, 2 * time.Hour, time.Hour},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
			chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
			if err == nil && row.mail {
				_, err = reg.Send(ctx, chat, nil, "tester", "hello", false)
			}
			if err == nil && row.due != 0 {
				_, err = reg.AddSchedule(ctx, registry.Schedule{ToChat: chat.ChatID, Body: "later", NextAt: time.Now().Add(row.due).UnixMilli()})
			}
			if err != nil {
				t.Fatal(err)
			}
			var next time.Duration
			for range row.passes {
				// A refused message is an error of the pass, which still says when to look again.
				if next, err = Pass(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error { return row.inject }, noPerform, false); err != nil && err.Error() != "refused" {
					t.Fatal(err)
				}
			}
			if next != row.want && next.Round(time.Minute) != row.want {
				t.Fatalf("Pass rests %v; want %v", next, row.want)
			}
		})
	}
}

// A reap that fails stops nothing else of the pass, and is returned by it,
// a quiet one too.
func TestPassServesPastAReapThatFails(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name  string
		mail  bool
		wrote int
	}{{"mail waiting", true, 1}, {"nothing waiting", false, 0}} {
		t.Run(row.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crosschat.db")
			reg := openAt(t, path)
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			host := self(t)
			pane, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "pane", HostPID: host.PID, HostStart: host.Start})
			if err != nil {
				t.Fatal(err)
			}
			headless, err := reg.Mint(ctx, registry.Chat{Engine: "claude", Hosting: registry.HostingHeadless})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("UPDATE chat SET runner_pid = ?, runner_start = ? WHERE chat_id = ?", host.PID, host.Start+"1", headless.ChatID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("CREATE TRIGGER stuck BEFORE UPDATE OF runner_pid ON chat BEGIN SELECT RAISE(FAIL, 'runner stuck'); END"); err != nil {
				t.Fatal(err)
			}
			if row.mail {
				if _, err := reg.Send(ctx, pane, nil, "tester", "hi", false); err != nil {
					t.Fatal(err)
				}
			}
			wrote := 0
			inject := func(context.Context, registry.Chat, string) error { wrote++; return nil }
			_, err = Pass(ctx, reg, fakeEngine{name: "claude"}, host, inject, noPerform, false)
			if err == nil || !strings.Contains(err.Error(), "runner stuck") || wrote != row.wrote {
				t.Fatalf("Pass = %v with %d messages written; want the stuck runner named and %d", err, wrote, row.wrote)
			}
		})
	}
}

// A message that went in and could not be marked at once is marked by the
// same waker, so it never goes in again.
func TestAMarkThatFailsOnceIsMadeAgainNotTheInjection(t *testing.T) {
	ctx := context.Background()
	reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
	db, err := sql.Open("sqlite", reg.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, chat, nil, "tester", "hi", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE gate (n INTEGER)", "INSERT INTO gate VALUES (2)", // FAIL keeps what the trigger wrote: it refuses twice
		"CREATE TRIGGER stuck BEFORE UPDATE OF delivered_at ON message WHEN (SELECT n FROM gate) > 0 BEGIN UPDATE gate SET n = n - 1; SELECT RAISE(FAIL, 'stuck'); END",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	sent := 0
	for look := range 3 {
		if _, err := Pass(ctx, reg, fakeEngine{name: "claude"}, host, func(context.Context, registry.Chat, string) error { sent++; return nil }, noPerform, false); err != nil {
			t.Logf("look %d: %v", look, err)
		}
		// every claim's lease runs out before the next look
		if _, err := db.Exec("UPDATE message SET claimed_at = claimed_at - ? WHERE claimed_at > 0", registry.ClaimLease+1000); err != nil {
			t.Fatal(err)
		}
		if err := reg.ReapHosts(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var left int
	if err := db.QueryRow("SELECT n FROM gate").Scan(&left); err != nil || left != 0 {
		t.Fatalf("refusals left = %d, %v; want both used", left, err)
	}
	if m, err := reg.Message(ctx, id); err != nil || sent != 1 || m.DeliveredAt == 0 {
		t.Fatalf("message went in %d times, delivered at %d, %v; want once, delivered", sent, m.DeliveredAt, err)
	}
}

// Claude's message is marked while its connection still lingers, so a chat
// ended within that time does not get it again when it is reopened.
func TestAClaudeMessageIsMarkedBeforeItsConnectionCloses(t *testing.T) {
	ctx := context.Background()
	reg, host := openAt(t, filepath.Join(t.TempDir(), "crosschat.db")), self(t)
	dir, err := os.MkdirTemp("", "ccl") // a socket's path is short on macOS
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: host.PID, HostStart: host.Start, Wake: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, chat, nil, "tester", "hi", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Deliver(ctx, reg, engine.Claude{}, chat, engine.Claude{}.Wake, nil, noPerform); err != nil {
		t.Fatal(err)
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if m, err := reg.Message(ctx, id); err != nil || m.DeliveredAt == 0 {
		t.Fatalf("message = %+v, %v; want delivered", m, err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	read := 0
	buf := make([]byte, 4096)
	for err == nil {
		var n int
		n, err = conn.Read(buf)
		read += n
	}
	if read == 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("receiver read %d bytes, then %v; want the frame and the connection still open", read, err)
	}
}
