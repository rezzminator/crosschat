package transcript

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
)

func ms(t *testing.T, s string) int64 {
	t.Helper()
	at := parseTime(s)
	if at.IsZero() {
		t.Fatalf("bad time %q", s)
	}
	return at.UnixMilli()
}

func TestFactsOfEachEngine(t *testing.T) {
	claudeTurn := `{"type":"user","cwd":"/work/pier","timestamp":"2026-01-02T03:00:00Z","message":{"role":"user","content":"Paint the pier"}}
{"type":"assistant","timestamp":"2026-01-02T03:00:05Z","message":{"role":"assistant","model":"m-old","stop_reason":"tool_use","usage":{"input_tokens":1},"content":[{"type":"text","text":"Looking first"},{"type":"tool_use","name":"Read","input":{}}]}}
`
	claudeDone := `{"type":"assistant","effort":"high","timestamp":"2026-01-02T03:00:09Z","message":{"role":"assistant","model":"m-new","stop_reason":"end_turn","usage":{"input_tokens":2,"cache_read_input_tokens":30,"cache_creation_input_tokens":400},"content":[{"type":"text","text":"Painted"}]}}
{"type":"assistant","timestamp":"2026-01-02T03:00:10Z","isSidechain":true,"message":{"model":"m-sub","stop_reason":"end_turn","usage":{"input_tokens":9},"content":[{"type":"text","text":"sub"}]}}
{"type":"assistant","timestamp":"2026-01-02T03:00:11Z","message":{"model":"<synthetic>","usage":{"input_tokens":0},"content":[]}}
`
	codexHead := `{"type":"session_meta","timestamp":"2026-01-02T03:00:00Z","payload":{"id":"t1","cwd":"/work/pier","source":"cli"}}
`
	codexTurn := `{"type":"event_msg","timestamp":"2026-01-02T03:00:01Z","payload":{"type":"task_started"}}
{"type":"response_item","timestamp":"2026-01-02T03:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Paint the pier"}]}}
{"type":"response_item","timestamp":"2026-01-02T03:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"commentary"}]}}
`
	codexDone := `{"type":"turn_context","payload":{"cwd":"/work/dock","model":"g-1","effort":"low"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":500},"model_context_window":2000}}}
{"type":"event_msg","payload":{"type":"token_count","info":null}}
{"type":"event_msg","timestamp":"2026-01-02T03:00:07Z","payload":{"type":"task_complete","last_agent_message":"Painted"}}
`
	prompt, promptAt := "Paint the pier", ms(t, "2026-01-02T03:00:00Z")
	for _, row := range []struct {
		name, engine, body string
		want               Facts
	}{
		{"claude mid-turn: commentary is no answer", "claude", claudeTurn, Facts{Prompt: prompt, PromptAt: promptAt, Directory: "/work/pier", Model: "m-old", ContextTokens: 1}},
		{"claude done, sub-agent and synthetic rows ignored", "claude", claudeTurn + claudeDone, Facts{Prompt: prompt, PromptAt: promptAt, Answer: "Painted", AnswerAt: ms(t, "2026-01-02T03:00:09Z"), Directory: "/work/pier", Model: "m-new", Effort: "high", ContextTokens: 432}},
		{"claude empty", "claude", "", Facts{}},
		{"claude malformed line", "claude", "{\"type\":\n" + claudeTurn, Facts{Prompt: prompt, PromptAt: promptAt, Directory: "/work/pier", Model: "m-old", ContextTokens: 1}},
		{"codex mid-turn", "codex", codexHead + codexTurn, Facts{Prompt: prompt, PromptAt: promptAt + 1000, Turn: TurnOpen, Directory: "/work/pier"}},
		{"codex done", "codex", codexHead + codexTurn + codexDone, Facts{Prompt: prompt, PromptAt: promptAt + 1000, Answer: "Painted", AnswerAt: promptAt + 7000, Turn: TurnEnded, Directory: "/work/dock", Model: "g-1", Effort: "low", ContextTokens: 500, ContextWindow: 2000}},
		{"codex aborted keeps no answer", "codex", codexHead + codexTurn + `{"type":"event_msg","payload":{"type":"turn_aborted"}}`, Facts{Prompt: prompt, PromptAt: promptAt + 1000, Turn: TurnEnded, Directory: "/work/pier"}},
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(row.body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := FactsOf(registry.Chat{Engine: row.engine, SessionID: "s", TranscriptPath: path})
		got.Newest = Entry{}
		if err != nil || !reflect.DeepEqual(got, row.want) {
			t.Errorf("%s: FactsOf(%s) =\n %+v, %v\nwant\n %+v", row.name, path, got, err, row.want)
		}
	}
	if _, err := FactsOf(registry.Chat{Engine: "claude", SessionID: "gone", Home: t.TempDir()}); !errors.Is(err, ErrNotFound) {
		t.Errorf("facts of a session with no transcript = %v; want ErrNotFound", err)
	}

	home := opencodeStore(t, 1)
	db, err := sql.Open("sqlite", filepath.Join(home, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	facts := func(data string) Facts {
		t.Helper()
		if _, err := db.Exec(`UPDATE message SET data = ? WHERE id = 'm2'`, data); err != nil {
			t.Fatal(err)
		}
		f, err := FactsOf(registry.Chat{Engine: "opencode", SessionID: "ses_demo1", Home: home})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	ask := Facts{Prompt: "Please sketch the harbour lighthouse plan", PromptAt: 1000, Model: "p/m", Directory: "/work/pier", ContextTokens: 15, Turn: TurnEnded,
		Newest: Entry{Role: "tool", Tool: "write", Text: `{"path":"plan.md"}`, At: time.UnixMilli(2000).UTC()}}
	const head = `{"role":"assistant","providerID":"p","modelID":"m","path":{"cwd":"/work/pier"},"tokens":{"input":1,"output":2,"reasoning":3,"cache":{"read":4,"write":5}},"time":{"created":5,"completed":`
	open := ask
	open.Turn = TurnOpen
	done := ask
	done.Answer, done.AnswerAt = "Drafting the lighthouse plan now", 2000
	for _, row := range []struct {
		name, data string
		want       Facts
	}{
		{"finished", head + `9},"finish":"stop"}`, done},
		{"still writing", head + `0}}`, open},
		{"stopped for a tool", head + `9},"finish":"tool-calls"}`, open},
		{"failed", head + `9},"error":{"name":"x"}}`, ask},
	} {
		if got := facts(row.data); got != row.want {
			t.Errorf("opencode %s = %+v; want %+v", row.name, got, row.want)
		}
	}
}

// A session with no message says nothing of its turn.
func TestFactsOfAnOpenCodeSessionWithNoMessage(t *testing.T) {
	home := opencodeStore(t, 1)
	db, err := sql.Open("sqlite", filepath.Join(home, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("DELETE FROM message"); err != nil {
		t.Fatal(err)
	}
	f, err := FactsOf(registry.Chat{Engine: "opencode", SessionID: "ses_demo1", Home: home})
	if err != nil || f.Turn != TurnUnknown {
		t.Fatalf("FactsOf = %+v, %v; want no turn", f, err)
	}
}

// A turn its person stopped ends in an answer that says so.
func TestAnInterruptedTurnIsTheNewestEntry(t *testing.T) {
	for engine, line := range map[string]string{
		"claude": `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`,
		"codex":  `{"type":"event_msg","payload":{"type":"turn_aborted"}}`,
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := FactsOf(registry.Chat{Engine: engine, SessionID: "s", TranscriptPath: path, Directory: "/work"})
		if want := (Entry{Role: RoleAssistant, Text: "[turn aborted: interrupted]"}); got.Newest != want {
			t.Errorf("%s: newest entry %+v, %v; want %+v", engine, got.Newest, err, want)
		}
	}
}

func TestTailLinesDropsTheLineItsWindowCuts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		limit int64
		want  string
	}{{100, "one|two|three"}, {13, "one|two|three"}, {12, "two|three"}, {5, "three"}, {6, "three"}, {4, ""}} {
		lines, err := TailLines(path, row.limit)
		got := make([]string, len(lines))
		for i, l := range lines {
			got[i] = string(l)
		}
		if err != nil || strings.Join(got, "|") != row.want {
			t.Errorf("TailLines(%d) = %q, %v; want %q", row.limit, got, err, row.want)
		}
	}
	if _, err := TailLines(path+"x", 5); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("TailLines of no file = %v; want not exist", err)
	}
}

func TestStoreLookupsNameTheSessionOfAFolder(t *testing.T) {
	home := t.TempDir()
	since := time.Unix(100, 0)
	if ids, err := CodexThreads(home, "/work/pier", since); err != nil || ids != nil {
		t.Errorf("CodexThreads with no store = %q, %v; want none", ids, err)
	}
	exec := func(file string, stmts ...string) {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(home, file))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	exec("state_5.sqlite", `CREATE TABLE threads (id TEXT, rollout_path TEXT, created_at INTEGER, updated_at INTEGER, source TEXT, cwd TEXT)`,
		`INSERT INTO threads VALUES ('early','',99,900,'cli','/work/pier'),('a','',100,300,'cli','/work/pier'),('b','',101,400,'cli','/work/pier'),('exec','',102,500,'exec','/work/pier'),('else','',103,600,'cli','/work/dock')`)
	if ids, err := CodexThreads(home, "/work/pier", since); err != nil || strings.Join(ids, ",") != "b,a" {
		t.Errorf("CodexThreads = %q, %v; want b,a", ids, err)
	}
	exec("opencode.db", `CREATE TABLE session (id TEXT, parent_id TEXT, directory TEXT, title TEXT, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT)`, `CREATE TABLE part (id TEXT)`,
		`INSERT INTO session VALUES ('old',NULL,'/work/pier','Old',99999),('root',NULL,'/work/pier','Root',100000),('child','root','/work/pier','Child',200000)`)
	for _, row := range []struct{ id, dir, want string }{{"", "/work/pier", "root"}, {"old", "/elsewhere", "old"}, {"", "/work/dock", ""}, {"nope", "/work/pier", ""}} {
		s, err := FindOpenCodeSession(home, row.id, row.dir, since)
		if s.ID != row.want || (row.want == "") != errors.Is(err, ErrNotFound) {
			t.Errorf("FindOpenCodeSession(%q, %s) = %+v, %v; want %q", row.id, row.dir, s, err, row.want)
		}
	}
}
