package adopt

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/registry"
)

// A session closed before crosschat was installed becomes an ended chat when
// its whole id is asked for, from any home a chat ran in; a sub-agent's never.
func TestStoredRecordsASessionOnlyItsEngineHolds(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mine, other, codex, opencode := filepath.Join(root, "mine"), filepath.Join(root, "other"), filepath.Join(root, "codex"), filepath.Join(root, "opencode")
	t.Setenv("CLAUDE_CONFIG_DIR", mine)
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("OPENCODE_CONFIG_DIR", opencode)
	omp := filepath.Join(root, "omp")
	t.Setenv("PI_CODING_AGENT_DIR", omp)
	id := func(n int) string { return fmt.Sprintf("%08d-1111-4222-8333-444444444444", n) }
	turn := `{"type":"user","cwd":"/work/pier","timestamp":"2026-01-02T03:00:00Z","message":{"role":"user","content":"Paint the pier"}}
{"type":"assistant","timestamp":"2026-01-02T03:00:09Z","message":{"role":"assistant","model":"m-1","stop_reason":"end_turn","content":[{"type":"text","text":"Painted"}]}}
`
	write(t, filepath.Join(mine, "projects", "-work-pier", id(1)+".jsonl"), turn)
	write(t, filepath.Join(other, "projects", "-work-pier", id(2)+".jsonl"), turn)
	rollout := func(n int, source string) {
		write(t, filepath.Join(codex, "sessions", "2026", "01", "02", "rollout-2026-01-02T03-00-00-"+id(n)+".jsonl"),
			`{"type":"session_meta","timestamp":"2026-01-02T03:00:00Z","payload":{"id":"`+id(n)+`","cwd":"/work/dock","source":`+source+`}}
{"type":"response_item","timestamp":"2026-01-02T03:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Paint the dock"}]}}
`)
	}
	rollout(3, `"cli"`)
	rollout(4, `{"subagent":"x"}`)
	write(t, filepath.Join(opencode, "opencode.db"), "")
	db, err := sql.Open("sqlite", filepath.Join(opencode, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		`CREATE TABLE session (id TEXT, title TEXT, directory TEXT, parent_id TEXT, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`INSERT INTO session VALUES ('ses_root', 'Lighthouse', '/work/light', '', 5), ('ses_sub', 'Helper', '/work/light', 'ses_root', 6)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	ompSession := func(path string, n int) {
		write(t, filepath.Join(omp, "sessions", "-work-reef", path), `{"type":"title","v":1,"title":"Reef","source":"user"}
{"type":"session","version":3,"id":"`+id(n)+`","cwd":"/work/reef"}
{"type":"message","timestamp":"2026-01-02T03:00:09Z","message":{"role":"user","content":[{"type":"text","text":"Paint the reef"}]}}
`)
	}
	ompSession("2026-01-02T03-00-00-000Z_"+id(5)+".jsonl", 5)
	ompSession("2026-01-02T03-00-00-000Z_"+id(5)+"/Painter.jsonl", 6)
	reg := openTemp(t)
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "lives-elsewhere", Home: other}); err != nil {
		t.Fatal(err)
	}
	said := int64(1767322809000) // 2026-01-02T03:00:09Z
	for _, row := range []struct {
		name, session string
		want          string // engine directory prompt answer model name ended_at launch, "" none
	}{
		{"claude, this home", id(1), fmt.Sprintf(`claude /work/pier "Paint the pier" "Painted" m-1 "" %d ""`, said)},
		{"claude, a home another chat ran in", id(2), fmt.Sprintf(`claude /work/pier "Paint the pier" "Painted" m-1 "" %d %q`, said, `{"env":{"CLAUDE_CONFIG_DIR":"`+other+`"}}`)},
		{"codex", id(3), fmt.Sprintf(`codex /work/dock "Paint the dock" ""  "" %d ""`, said-8000)},
		{"codex, a sub-agent's", id(4), ""},
		{"opencode", "ses_root", `opencode /work/light "" ""  "Lighthouse" - ""`},
		{"opencode, a sub-agent's", "ses_sub", ""},
		{"omp", id(5), fmt.Sprintf(`omp /work/reef "Paint the reef" ""  "Reef" %d ""`, said)},
		{"omp, a sub-agent's", id(6), ""},
		{"nobody's", id(9), ""},
		{"a prefix", id(1)[:13], ""},
		{"a name", "pier", ""},
	} {
		c, found, err := Stored(ctx, reg, row.session)
		if err != nil || found != (row.want != "") {
			t.Errorf("%s: Stored = %+v, %v, %v; want found %v", row.name, c, found, err, row.want != "")
			continue
		}
		if !found {
			continue
		}
		ended := fmt.Sprint(c.EndedAt)
		if c.Engine == "opencode" {
			ended = "-" // the store file's own time: nothing was said
		}
		if got := fmt.Sprintf("%s %s %q %q %s %q %s %q", c.Engine, c.Directory, c.LastPrompt, c.LastAnswer, c.Model, c.Name, ended, c.Launch); got != row.want || c.State != registry.StateEnded || c.EndReason != "stored" || c.KilledAt != 0 {
			t.Errorf("%s: recorded %s, %s (%s)\nwant %s, ended (stored)", row.name, got, c.State, c.EndReason, row.want)
		}
	}
	// the engine reported none of this: its last event stays the one it had
	if at, err := reg.LastEvent(ctx, "codex"); err != nil || at != 0 {
		t.Errorf("codex's last event = %d, %v; want none", at, err)
	}
}
