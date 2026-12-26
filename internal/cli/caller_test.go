package cli

import (
	"context"
	"errors"
	"testing"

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
