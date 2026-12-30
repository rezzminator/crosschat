package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// A scan that could not read another process still answers with the caller it did record; with none, it fails.
func TestDetectCallerKeepsAChatRecordedByAFailingScan(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, t.TempDir()+"/crosschat.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	t.Setenv("CROSSCHAT_SESSION", "")
	t.Setenv("CODEX_THREAD_ID", "s-caller")
	unread := errors.New("another process could not be read")
	previous := scanRunning
	t.Cleanup(func() { scanRunning = previous })

	scanRunning = func(context.Context, *registry.Registry) ([]error, error) { return nil, unread }
	if chat, err := detectCaller(ctx, reg); chat != nil || !errors.Is(err, unread) {
		t.Fatalf("detectCaller with nothing recorded = %v, %v; want the scan's error", chat, err)
	}
	scanRunning = func(ctx context.Context, reg *registry.Registry) ([]error, error) {
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s-caller", Directory: "/work"}); err != nil {
			t.Fatal(err)
		}
		return nil, unread
	}
	chat, err := detectCaller(ctx, reg)
	if err != nil || chat == nil || chat.SessionID != "s-caller" {
		t.Fatalf("detectCaller = %v, %v; want the recorded caller", chat, err)
	}
}

// A shell of a side conversation, which Codex keeps no rollout of, runs inside the chat of its process; one of a
// thread with a rollout nobody recorded does not.
func TestDetectCallerOfACodexThreadNoChatHolds(t *testing.T) {
	const thread = "01a29999-e999-70e2-ac69-01475838b635"
	ctx := context.Background()
	home := t.TempDir()
	reg, err := registry.Open(ctx, t.TempDir()+"/crosschat.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CROSSCHAT_SESSION", "")
	t.Setenv("CODEX_THREAD_ID", thread)
	previous := scanRunning
	t.Cleanup(func() { scanRunning = previous })
	scanRunning = func(context.Context, *registry.Registry) ([]error, error) { return nil, nil }
	up, err := proc.Ancestors(os.Getpid())
	if err != nil || len(up) == 0 {
		t.Fatalf("ancestors = %v, %v", up, err)
	}
	host := up[0]
	want, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s-main", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	if chat, err := detectCaller(ctx, reg); err != nil || chat == nil || chat.ChatID != want.ChatID {
		t.Fatalf("detectCaller = %v, %v; want chat %s", chat, err, want.ChatID)
	}
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-2026-12-21T18-00-00-"+thread+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if chat, err := detectCaller(ctx, reg); err != nil || chat != nil {
		t.Fatalf("detectCaller of a thread with a rollout = %v, %v; want none", chat, err)
	}
}

// A shell of an omp chat names its session; one of its sub-agents names the sub-agent's, whose file lies in the
// folder of the chat's own. An engine started from such a shell is the caller itself.
func TestDetectCallerInAnOmpShell(t *testing.T) {
	const session, helper = "01a20000-0000-7000-8000-000000000001", "01a20000-0000-7000-8000-000000000002"
	ctx := context.Background()
	reg, err := registry.Open(ctx, t.TempDir()+"/crosschat.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	previous := scanRunning
	t.Cleanup(func() { scanRunning = previous })
	scanRunning = func(context.Context, *registry.Registry) ([]error, error) { return nil, nil }
	start := func(eng, session string, host proc.Process) string {
		t.Helper()
		c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: eng, SessionID: session, HostPID: host.PID, HostStart: host.Start})
		if err != nil {
			t.Fatal(err)
		}
		return c.ChatID
	}
	want := start("omp", session, proc.Process{PID: 1 << 30, Start: "elsewhere"}) // a command omp's daemon runs is under no omp
	calls := func(name, id, file, want string) {
		t.Helper()
		t.Setenv("PI_SESSION_ID", id)
		t.Setenv("PI_SESSION_FILE", file)
		chat, err := detectCaller(ctx, reg)
		got := ""
		if chat != nil {
			got = chat.ChatID
		}
		if err != nil || got != want {
			t.Errorf("%s: detectCaller = %q, %v; want %q", name, got, err, want)
		}
	}
	t.Setenv("CROSSCHAT_SESSION", "")
	t.Setenv("CODEX_THREAD_ID", "")
	stem := "/h/sessions/-work/2026-01-02T03-04-05-000Z_" + session
	calls("the chat's shell", session, stem+".jsonl", want)
	calls("a sub-agent's shell", helper, stem+"/Painter.jsonl", want)
	calls("a session nobody recorded", helper, "", "")

	up, err := proc.Ancestors(os.Getpid())
	if err != nil || len(up) == 0 {
		t.Fatalf("ancestors = %v, %v", up, err)
	}
	nearer := start("claude", "nearer", up[0])
	calls("a shell of Claude Code started from it", session, stem+".jsonl", nearer)
	t.Setenv("CROSSCHAT_SESSION", "nearer")
	if chat, err := detectCaller(ctx, reg); err != nil || chat == nil || chat.SessionID != "nearer" {
		t.Errorf("with both named: %v, %v; want the nearer chat", chat, err)
	}
}
