package watch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// lines is a writer whose lines a test reads while the watch still writes.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

var seconds = regexp.MustCompile(`_seconds=\d+`)

// got is the lines so far, their seconds counts replaced by N.
func (l *lines) got() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	text := strings.TrimSpace(seconds.ReplaceAllString(l.buf.String(), "_seconds=N"))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func (l *lines) await(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := l.got(); len(got) >= n {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("watch printed %q; want %d lines", l.got(), n)
	return nil
}

func newRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := registry.Open(context.Background(), filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	return reg
}

func event(t *testing.T, reg *registry.Registry, kind registry.Kind, name string, mod func(*registry.Event)) {
	t.Helper()
	e := registry.Event{Kind: kind, Engine: "codex", SessionID: "s-" + name, Name: name, NameSource: "user", Directory: "/work/" + name}
	if mod != nil {
		mod(&e)
	}
	if _, err := reg.Record(context.Background(), e); err != nil {
		t.Fatal(err)
	}
}

func start(ctx context.Context, reg *registry.Registry, out *lines, o Options, targets ...string) (done chan struct{}, res *Result, err *error) {
	done, res, err = make(chan struct{}), new(Result), new(error)
	o.Poll = 5 * time.Millisecond
	go func() {
		defer close(done)
		*res, *err = Run(ctx, reg, out, out, targets, o)
	}()
	return
}

func finish(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not end")
	}
}

func TestWatchPrintsEachRestOnceAndTheExit(t *testing.T) {
	reg := newRegistry(t)
	event(t, reg, registry.Start, "w1", nil)
	var out lines
	done, res, err := start(context.Background(), reg, &out, Options{}, "w1")
	out.await(t, 1)
	event(t, reg, registry.Prompt, "w1", func(e *registry.Event) { e.Prompt = "go" })
	time.Sleep(30 * time.Millisecond) // several polls of the busy chat print nothing
	event(t, reg, registry.Stop, "w1", func(e *registry.Event) { e.Answer = "done" })
	out.await(t, 2)
	event(t, reg, registry.End, "w1", func(e *registry.Event) { e.Source = "exit" })
	finish(t, done)
	want := []string{"IDLE w1 idle_seconds=N", "IDLE w1 idle_seconds=N", "EXIT w1"}
	if got := out.got(); strings.Join(got, "|") != strings.Join(want, "|") || *err != nil || res.Ended["w1"] != "EXIT" {
		t.Errorf("watch printed %q, error %v, ended %v; want %q and EXIT", got, *err, res.Ended, want)
	}
}

// A turn that began and ended between two polls is a new rest: the chat
// never looked busy, yet its answer is new.
func TestWatchPrintsTheRestAfterATurnBetweenPolls(t *testing.T) {
	reg := newRegistry(t)
	event(t, reg, registry.Start, "w1", nil)
	var out lines
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, _, _ := start(ctx, reg, &out, Options{}, "w1")
	out.await(t, 1)
	event(t, reg, registry.Stop, "w1", func(e *registry.Event) { e.Answer = "done between polls" })
	got := out.await(t, 2)
	cancel()
	finish(t, done)
	if want := []string{"IDLE w1 idle_seconds=N", "IDLE w1 idle_seconds=N"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("watch printed %q; want %q", got, want)
	}
}

func TestWatchTransitions(t *testing.T) {
	reg := newRegistry(t)
	event(t, reg, registry.Start, "w2", nil)
	var out lines
	done, _, err := start(context.Background(), reg, &out, Options{Transitions: true}, "w2")
	out.await(t, 1)
	event(t, reg, registry.Prompt, "w2", func(e *registry.Event) { e.Prompt = "go" })
	out.await(t, 2)
	event(t, reg, registry.Stop, "w2", func(e *registry.Event) { e.Error = "rate limited" })
	out.await(t, 3)
	event(t, reg, registry.End, "w2", func(e *registry.Event) { e.Source = "exit" })
	finish(t, done)
	want := []string{"SEEN w2 idle idle_seconds=N", "WORKING w2", "IDLE w2 idle_seconds=N error=rate limited", "EXIT w2"}
	if got := out.got(); strings.Join(got, "|") != strings.Join(want, "|") || *err != nil {
		t.Errorf("watch printed %q, error %v; want %q", got, *err, want)
	}
}

func TestWatchNoWorkingPutsTheAnswerOnTheIdleLine(t *testing.T) {
	reg := newRegistry(t)
	event(t, reg, registry.Start, "w3", nil)
	event(t, reg, registry.Prompt, "w3", func(e *registry.Event) { e.Prompt = "go" })
	var out lines
	done, _, _ := start(context.Background(), reg, &out, Options{Transitions: true, NoWorking: true, Once: true}, "w3")
	out.await(t, 1)
	event(t, reg, registry.Stop, "w3", func(e *registry.Event) { e.Answer = "\n  first   line \nsecond" })
	finish(t, done)
	want := []string{"SEEN w3 working", `IDLE w3 idle_seconds=N answer="first line"`}
	if got := out.got(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("watch printed %q; want %q", got, want)
	}
}

func TestWatchTargets(t *testing.T) {
	reg := newRegistry(t)
	for _, n := range []string{"g-1", "g-2", "other"} {
		event(t, reg, registry.Start, n, nil)
	}
	g1, err1 := reg.ByName(context.Background(), "g-1")
	ref := "tmux:/tmp/s/cc-1:%4"
	if err1 != nil || len(g1) != 1 {
		t.Fatalf("g-1 = %v, %v", g1, err1)
	}
	host := proc.Process{PID: os.Getpid()}
	if host.Start, err1 = proc.Start(host.PID); err1 != nil {
		t.Fatal(err1)
	}
	if _, err := reg.Set(context.Background(), g1[0].ChatID, registry.Patch{Terminal: &ref, Host: &host}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), reg, &lines{}, &lines{}, []string{"ghost"}, Options{Poll: time.Millisecond}); !errors.As(err, new(*address.ErrNotFound)) {
		t.Errorf("an unknown target = %v; want ErrNotFound", err)
	}
	if _, err := Run(context.Background(), reg, &lines{}, &lines{}, []string{"g-[1"}, Options{Poll: time.Millisecond}); !errors.Is(err, ErrBadTarget) {
		t.Errorf("a malformed glob = %v; want ErrBadTarget", err)
	}
	var out lines
	hooks := filepath.Join(t.TempDir(), "hooks")
	ctx, cancel := context.WithCancel(context.Background())
	done, _, err := start(ctx, reg, &out, Options{Once: true, OnIdle: `printf '%s %s [%s]\n' "$CROSSCHAT_CHAT_NAME" "$CROSSCHAT_CHAT_STATE" "${CROSSCHAT_CHAT_TERMINAL-unset}" >> ` + hooks}, "g-*")
	out.await(t, 2)
	cancel()
	finish(t, done)
	b, _ := os.ReadFile(hooks)
	got := out.got()
	slices.Sort(got)
	if strings.Join(got, "|") != "IDLE g-1 idle_seconds=N|IDLE g-2 idle_seconds=N" || *err != context.Canceled {
		t.Errorf("glob watch printed %q, error %v; want g-1 and g-2 only", got, *err)
	}
	hookLines := strings.Split(strings.TrimSpace(string(b)), "\n")
	slices.Sort(hookLines)
	if strings.Join(hookLines, "|") != "g-1 idle [tmux:/tmp/s/cc-1:%4]|g-2 idle []" {
		t.Errorf("hook ran %q; want g-1 idle in its terminal and g-2 idle in none", hookLines)
	}

	// With transitions a target that never existed is SEEN dead; its end is DEAD, not EXIT.
	var seen lines
	done, res, _ := start(context.Background(), reg, &seen, Options{Transitions: true}, "ghost")
	finish(t, done)
	if got := seen.got(); strings.Join(got, "|") != "SEEN ghost dead" || res.Ended["ghost"] != "DEAD" {
		t.Errorf("unknown target with transitions printed %q ended %v; want SEEN ghost dead and DEAD", got, res.Ended)
	}
}
