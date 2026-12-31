package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func TestCodexTellsWhenItAsksForASubAgentsTools(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := proc.Process{PID: 4242, Start: "s"}
	for sid, pid := range map[string]int{"mine": host.PID, "elsewhere": 77, "shared": 0} {
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: sid, HostPID: pid, HostStart: "s"}); err != nil {
			t.Fatal(err)
		}
	}
	asked := time.Now()
	sub := `{"subagent":{"thread_spawn":{"depth":1}}}`
	for _, row := range []struct {
		name, source, root string
		age                time.Duration
		want               bool
	}{
		{"a sub-agent of this process's chat", sub, "mine", time.Second, true},
		{"one of a chat not recorded yet", sub, "new", time.Second, true},
		{"one of a chat under a shared server", sub, "shared", time.Second, true},
		{"one of another process's chat", sub, "elsewhere", time.Second, false},
		{"one made long before", sub, "mine", time.Minute, false},
		{"a person's thread", `"cli"`, "mine", time.Second, false},
	} {
		home := t.TempDir()
		t.Setenv("CODEX_HOME", home)
		born := asked.Add(-row.age)
		hex := fmt.Sprintf("%012x", born.UnixMilli())
		id := hex[:8] + "-" + hex[8:] + "-7000-8000-000000000001"
		dir := filepath.Join(home, "sessions", born.Format("2006/01/02"))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"session_id":%q,"cwd":"/work","source":%s}}`+"\n", id, row.root, row.source)
		if err := os.WriteFile(filepath.Join(dir, "rollout-"+born.Format("2006-01-02T15-04-05")+"-"+id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := (Codex{}).ListsForSubAgent(ctx, reg, host, asked); err != nil || got != row.want {
			t.Errorf("%s: %v, %v; want %v", row.name, got, err, row.want)
		}
	}
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "none"))
	if got, err := (Codex{}).ListsForSubAgent(ctx, reg, host, asked); err != nil || got {
		t.Errorf("a home with no session: %v, %v; want false", got, err)
	}
}
