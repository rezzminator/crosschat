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
