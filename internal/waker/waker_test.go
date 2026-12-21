package waker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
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
		})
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
				if err := hookReg.Delivered(ctx, m.ID); err != nil {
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
		})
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
	if err := Pass(ctx, reg, eng, host, refused, true); err == nil || err.Error() != "socket refused" {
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
	}, false); err != nil {
		t.Fatal(err)
	}
	want := "p1: one\n\n— crosschat message from a shell (tester); it has no reply address."
	if len(got) != 1 || got[0] != want {
		t.Fatalf("injected %q; want [%q]", got, want)
	}
	if m, err := reg.Message(ctx, id); err != nil || m.DeliveredAt == 0 {
		t.Fatalf("message after inject = %+v, %v; want delivered", m, err)
	}
	if m, err := reg.Message(ctx, elsewhere); err != nil || m.ClaimedAt != 0 || m.DeliveredAt != 0 || m.Attempts != 0 {
		t.Fatalf("other host's message = %+v, %v; want untouched", m, err)
	}
}
