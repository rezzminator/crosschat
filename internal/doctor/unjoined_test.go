package doctor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// A Codex chat with no prompt yet takes a typed message, so it is not named as taking none.
func TestUnjoinedPassesOverAPromptlessCodexChatWithAPane(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ terminal, status string }{{"tmux:/s:%1", "ok"}, {"", "WARN"}} {
		c := registry.Chat{ChatID: "c1", Engine: "codex", State: registry.StateIdle, Hosting: registry.HostingPane, HostPID: os.Getpid(), HostStart: start, Terminal: row.terminal}
		if got := unjoined(ctx, reg, []registry.Chat{c}, nil); got.Status != row.status {
			t.Errorf("terminal %q: %s; want %s", row.terminal, got, row.status)
		}
	}
}
