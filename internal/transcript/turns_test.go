package transcript

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rezzminator/crosschat/internal/registry"
)

// marks is each entry as role[ error]: text.
func marks(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		role := e.Role
		if e.Tool != "" {
			role += " " + e.Tool
		}
		out = append(out, role+": "+e.Text)
	}
	return out
}

func TestTurnsOfEachEngine(t *testing.T) {
	const sent = "what <is> \"it\"?"
	const quoted = `what <is> \"it\"?`
	claudeUser := func(kind, text string) string {
		return `{"type":"user","origin":{"kind":"` + kind + `"},"message":{"content":"` + text + `"}}` + "\n"
	}
	claudeSaid := func(stop, text string) string {
		return `{"type":"assistant","message":{"stop_reason":"` + stop + `","content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
	}
	codexUser := func(role, from, text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"` + role + `","content":[{"type":"input_text","text":"` + text + `"}],"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"provenance":{"type":"` + from + `"}}]}}}` + "\n"
	}
	for _, row := range []struct {
		name, engine, body string
		want               []string
	}{
		{"claude: the row that brought the text, a person's prompts, final answers alone", "claude",
			`{"type":"queue-operation","content":"` + quoted + `"}` + "\n" +
				`{"type":"user","isMeta":true,"origin":{"kind":"peer"},"message":{"content":"Another session:\n` + quoted + `"}}` + "\n" +
				claudeSaid("tool_use", "looking") + claudeSaid("end_turn", "a1") +
				claudeUser("human", "more") + claudeUser("human", "<command-message>go</command-message>") +
				claudeUser("task-notification", "<task-notification>done") + claudeUser("peer", "a report") +
				`{"type":"user","message":{"content":"no origin"}}` + "\n" +
				`{"type":"user","isMeta":true,"origin":{"kind":"human"},"message":{"content":"injected"}}` + "\n" +
				`{"type":"user","isCompactSummary":true,"origin":{"kind":"human"},"message":{"content":"` + quoted + `"}}` + "\n" +
				claudeSaid("", "partial") +
				`{"type":"user","isSidechain":true,"origin":{"kind":"human"},"message":{"content":"sub"}}` + "\n",
			[]string{"sent: ", "assistant: a1", "user: more", "user: <command-message>go</command-message>"}},
		{"claude: a hook's context brings the text", "claude",
			`{"type":"attachment","attachment":{"type":"hook_additional_context","content":["` + quoted + `"]}}` + "\n",
			[]string{"sent: "}},
		{"claude: an API error ends a turn in the answer's place", "claude",
			`{"type":"assistant","isApiErrorMessage":true,"message":{"stop_reason":"stop_sequence","content":[{"type":"text","text":"API Error: overloaded"}]}}` + "\n",
			[]string{"assistant error: API Error: overloaded"}},
		{"claude: an interrupt and an empty end are turns with no answer", "claude",
			`{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user]"}]}}` + "\n" + claudeSaid("end_turn", ""),
			[]string{"assistant none: the turn was interrupted before it answered", "assistant none: the turn ended with no answer"}},
		{"codex: an aborted turn and one with no final message", "codex",
			`{"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":null}}` + "\n",
			[]string{"assistant none: the turn was interrupted before it answered", "assistant none: the turn ended with no answer"}},
		{"claude: empty and malformed", "claude", "\n{\"type\":\n", nil},
		{"codex: provenance tells a person, a sub-agent's report is none", "codex",
			codexUser("developer", "harness", quoted) + codexUser("developer", "user", "not a person") + codexUser("user", "agents_md", "rules") + codexUser("user", "user", "more") +
				`{"type":"response_item","payload":{"type":"agent_message","content":[{"type":"input_text","text":"FINAL_ANSWER"}]}}` + "\n" +
				`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"no metadata"}]}}` + "\n" +
				`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"commentary"}]}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"a1"}}` + "\n",
			[]string{"sent: ", "user: more", "assistant: a1"}},
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(row.body), 0o600); err != nil {
			t.Fatal(err)
		}
		src, err := OpenTurns(registry.Chat{Engine: row.engine, SessionID: "s", TranscriptPath: path}, sent+"\n") // an engine trims what it takes
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := src.Entries(0)
		if err != nil || !slices.Equal(marks(got), row.want) {
			t.Errorf("%s: turns = %q, %v; want %q", row.name, marks(got), err, row.want)
		}
	}
}

func TestTurnsOfAnOpenCodeStore(t *testing.T) {
	home := opencodeStore(t, 1)
	db, err := sql.Open("sqlite", filepath.Join(home, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`DELETE FROM message`, `DELETE FROM part`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for i, m := range []struct{ id, data, part string }{
		{"m1", `{"role":"user"}`, `{"type":"text","text":"ask me"}`},
		{"m2", `{"role":"assistant","finish":"tool-calls"}`, `{"type":"text","text":"looking"}`},
		{"m3", `{"role":"assistant","finish":"stop"}`, `{"type":"text","text":"a1"}`},
		{"m4", `{"role":"user"}`, `{"type":"text","text":"task done","synthetic":true}`},
		{"m5", `{"role":"assistant","finish":"stop","error":{"name":"APIError"}}`, `{"type":"text","text":"half"}`},
		{"m6", `{"role":"user"}`, `{"type":"text","text":"more"}`},
		{"m7", `{"role":"assistant","time":{"created":1}}`, `{"type":"text","text":"still writing"}`},
	} {
		if _, err := db.Exec(`INSERT INTO message VALUES (?, 'ses_demo1', ?, ?)`, m.id, i, m.data); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO part VALUES (?, ?, 'ses_demo1', ?, ?)`, "p"+m.id, m.id, i, m.part); err != nil {
			t.Fatal(err)
		}
	}
	src, err := OpenTurns(registry.Chat{Engine: "opencode", SessionID: "ses_demo1", Home: home}, "ask me")
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := src.Entries(0)
	want := []string{"sent: ", "user: ask me", "assistant: a1", "assistant error: half", "user: more"}
	if err != nil || !slices.Equal(marks(got), want) {
		t.Errorf("opencode turns = %q, %v; want %q", marks(got), err, want)
	}

	// A prompt queued behind a message still being written does not hide its answer.
	for _, q := range []string{
		`INSERT INTO message VALUES ('m8', 'ses_demo1', 7, '{"role":"user"}')`,
		`INSERT INTO part VALUES ('pm8', 'm8', 'ses_demo1', 7, '{"type":"text","text":"queued"}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	got, next, err := src.Entries(0)
	if err != nil || next != 6 {
		t.Fatalf("opencode turns while m7 is written: next = %d, %v; want 6", next, err)
	}
	if _, err := db.Exec(`UPDATE message SET data = '{"role":"assistant","finish":"stop","time":{"created":1,"completed":2}}' WHERE id = 'm7'`); err != nil {
		t.Fatal(err)
	}
	got, next, err = src.Entries(next)
	want = []string{"assistant: still writing", "user: queued"}
	if err != nil || next != 8 || !slices.Equal(marks(got), want) {
		t.Errorf("opencode turns after m7 = %q, %d, %v; want %q, 8", marks(got), next, err, want)
	}
}
