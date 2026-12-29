package transcript

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

const (
	claudeFixture = "testdata/claude/projects/-work-demo/aaaaaaaa-1111-2222-3333-444444444444.jsonl"
	codexFixture  = "testdata/codex/sessions/2026/01/02/rollout-2026-01-02T03-04-05-bbbbbbbb-1111-2222-3333-444444444444.jsonl"
)

func TestEntriesOfFixtures(t *testing.T) {
	at := func(s string) time.Time { return parseTime(s) }
	cases := []struct {
		name, path, engine string
		want               []Entry
	}{
		{"claude", claudeFixture, "claude", []Entry{
			{Role: "user", Text: "Please sketch the harbour lighthouse plan", At: at("2026-01-02T03:04:05Z")},
			{Role: "assistant", Text: "Drafting the lighthouse plan now", At: at("2026-01-02T03:04:09Z")},
			{Role: "tool", Tool: "Write", Text: `{"file_path":"plan.md","content":"a < b"}`, At: at("2026-01-02T03:04:09Z")},
			{Role: "user", Text: `Now add a "foghorn" section`, At: at("2026-01-02T03:04:11Z")},
		}},
		{"codex", codexFixture, "codex", []Entry{
			{Role: "user", Text: "Please sketch the harbour lighthouse plan", At: at("2026-01-02T03:04:08Z")},
			{Role: "tool", Tool: "shell", Text: `{"command":["ls"]}`, At: at("2026-01-02T03:04:10Z")},
			{Role: "tool", Tool: "apply_patch", Text: "*** Begin Patch", At: at("2026-01-02T03:04:11Z")},
			{Role: "assistant", Text: "The lighthouse plan is drafted", At: at("2026-01-02T03:04:12Z")},
		}},
	}
	for _, c := range cases {
		src, engine, err := OpenPath(c.path)
		if err != nil || engine != c.engine {
			t.Fatalf("%s: OpenPath(%s) = engine %q, err %v; want %q", c.name, c.path, engine, err, c.engine)
		}
		got, next, err := src.Entries(0)
		if err != nil {
			t.Fatalf("%s: Entries: %v", c.name, err)
		}
		if next != len(c.want) || !equalEntries(got, c.want) {
			t.Errorf("%s: entries of %s\n got %+v (next %d)\nwant %+v", c.name, c.path, got, next, c.want)
		}
		tail, next2, _ := src.Entries(next - 1)
		if len(tail) != 1 || next2 != next {
			t.Errorf("%s: Entries(%d) = %d entries, next %d; want 1, %d", c.name, next-1, len(tail), next2, next)
		}
	}
	if _, _, err := OpenPath("testdata/claude/notes.txt"); err == nil {
		t.Error("OpenPath of a .txt file succeeded; want an error")
	}
}

func equalEntries(a, b []Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Role != b[i].Role || a[i].Text != b[i].Text || a[i].Tool != b[i].Tool || !a[i].At.Equal(b[i].At) {
			return false
		}
	}
	return true
}

func TestEntriesGrowAndPartialLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(flag int, s string) {
		f, err := os.OpenFile(path, flag, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	line := `{"type":"user","message":{"content":"first question here"}}`
	write(os.O_CREATE|os.O_WRONLY, line+"\n")
	src, _, err := OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	got, next, _ := src.Entries(0)
	if len(got) != 1 || next != 1 {
		t.Fatalf("first read: %d entries, next %d; want 1, 1", len(got), next)
	}
	half := `{"type":"assistant","message":{"content":"second ans`
	write(os.O_APPEND|os.O_WRONLY, half)
	got, next, _ = src.Entries(next)
	if len(got) != 0 || next != 1 {
		t.Fatalf("partial line: %d entries, next %d; want 0, 1", len(got), next)
	}
	write(os.O_APPEND|os.O_WRONLY, `wer"}}`+"\n")
	got, next, _ = src.Entries(next)
	if len(got) != 1 || got[0].Text != "second answer" || next != 2 {
		t.Fatalf("completed line: %+v next %d; want 'second answer', 2", got, next)
	}
}

func TestLocate(t *testing.T) {
	cases := []struct {
		engine, home, id string
		want             string // path, or "" for ErrNotFound, or "error"
	}{
		{"claude", "testdata/claude", "aaaaaaaa", claudeFixture},
		{"claude", "testdata/claude", "cccccccc", ""},
		{"claude", "testdata/claude", "a*", "error"},
		{"codex", "testdata/codex", "bbbbbbbb-1111", codexFixture},
		{"codex", "testdata/codex", "dddddddd", ""},
		{"codex", "testdata/codex", "../x", "error"},
	}
	for _, c := range cases {
		r, _ := For(c.engine)
		got, err := r.Locate(c.home, c.id)
		switch c.want {
		case "":
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s Locate(%q) = %q, %v; want ErrNotFound", c.engine, c.id, got, err)
			}
		case "error":
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Errorf("%s Locate(%q) = %q, %v; want an error that is not ErrNotFound", c.engine, c.id, got, err)
			}
		default:
			if err != nil || got != c.want {
				t.Errorf("%s Locate(%q) = %q, %v; want %q", c.engine, c.id, got, err, c.want)
			}
		}
	}
}

func TestFind(t *testing.T) {
	at := func(second int) time.Time { return time.Date(2026, 1, 2, 3, 4, second, 0, time.UTC) }
	cases := []struct {
		name, engine, home, excerpt string
		want                        []Hit
	}{
		{"claude two needles", "claude", "testdata/claude", "Please sketch the harbour lighthouse plan\nDrafting the lighthouse plan now\n", []Hit{{"claude", "aaaaaaaa-1111-2222-3333-444444444444", claudeFixture, 2, 2, at(5), at(11)}}},
		{"claude quotes", "claude", "testdata/claude", `Now add a "foghorn" section`, []Hit{{"claude", "aaaaaaaa-1111-2222-3333-444444444444", claudeFixture, 1, 1, at(5), at(11)}}},
		{"claude no match", "claude", "testdata/claude", "nothing like this appears anywhere", nil},
		{"codex one of two needles", "codex", "testdata/codex", "The lighthouse plan is drafted\n> a line the rollout never holds", []Hit{{"codex", "bbbbbbbb-1111-2222-3333-444444444444", codexFixture, 1, 2, at(5), at(13)}}},
		{"codex missing home", "codex", "testdata/none", "The lighthouse plan is drafted", nil},
	}
	for _, c := range cases {
		r, _ := For(c.engine)
		got, err := r.Find(c.home, c.excerpt)
		if err != nil {
			t.Errorf("%s: Find error %v", c.name, err)
		}
		if len(got) != len(c.want) || (len(got) == 1 && got[0] != c.want[0]) {
			t.Errorf("%s: hits %+v; want %+v", c.name, got, c.want)
		}
	}
	if _, err := (claudeReader{}).Find("testdata/claude", "  \n "); err == nil {
		t.Error("Find of an empty excerpt succeeded; want an error")
	}
}

func TestFindReportsUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "p")
	os.MkdirAll(dir, 0o755)
	good, bad := filepath.Join(dir, "good.jsonl"), filepath.Join(dir, "bad.jsonl")
	os.WriteFile(good, []byte(`{"type":"user","message":{"content":"the harbour lighthouse plan"}}`+"\n"), 0o644)
	os.WriteFile(bad, []byte("the harbour lighthouse plan"), 0o000)
	hits, err := claudeReader{}.Find(home, "the harbour lighthouse plan")
	if len(hits) != 1 || hits[0].SessionID != "good" {
		t.Errorf("hits %+v; want the readable session only", hits)
	}
	if err == nil || !strings.Contains(err.Error(), bad) {
		t.Errorf("error %v; want one naming %s", err, bad)
	}
}

func TestFollow(t *testing.T) {
	src, _, _ := OpenPath(claudeFixture)
	cases := []struct {
		name string
		o    FollowOptions
		want string
	}{
		{"from start", FollowOptions{FromStart: true}, "U Please sketch the harbour lighthouse plan\nA Drafting the lighthouse plan now\nT Write|{\"file_path\":\"plan.md\",\"content\":\"a < b\"}\nU Now add a \"foghorn\" section\n"},
		{"from end", FollowOptions{}, ""},
		{"filter with margin", FollowOptions{FromStart: true, Filter: regexp.MustCompile("foghorn"), Margin: 1}, "T Write|{\"file_path\":\"plan.md\",\"content\":\"a < b\"}\nU Now add a \"foghorn\" section\n"},
		{"filter no margin", FollowOptions{FromStart: true, Filter: regexp.MustCompile("Please|foghorn"), Margin: 0}, "U Please sketch the harbour lighthouse plan\nU Now add a \"foghorn\" section\n"},
		{"raw", FollowOptions{FromStart: true, Raw: true, Filter: regexp.MustCompile("^assistant")}, "assistant Drafting the lighthouse plan now\n"},
	}
	for _, c := range cases {
		var out bytes.Buffer
		if err := Follow(context.Background(), src, c.o, &out); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if out.String() != c.want {
			t.Errorf("%s: output\n got %q\nwant %q", c.name, out.String(), c.want)
		}
	}
}

func TestFollowEndsWhenChatGone(t *testing.T) {
	src, _, _ := OpenPath(claudeFixture)
	var out bytes.Buffer
	err := Follow(context.Background(), src, FollowOptions{FromStart: true, Follow: true, Poll: time.Millisecond, Alive: func() error { return ErrGone }}, &out)
	if !errors.Is(err, ErrGone) {
		t.Errorf("error %v; want ErrGone", err)
	}
	if !strings.HasSuffix(out.String(), "U Now add a \"foghorn\" section\n") {
		t.Errorf("output %q; want the transcript printed before the end", out.String())
	}
}

// opencodeStore builds a store of the given layout holding one session.
func opencodeStore(t *testing.T, version int) string {
	t.Helper()
	home := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(home, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE session (id TEXT)`,
		`CREATE TABLE message (id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`INSERT INTO session VALUES ('ses_demo1')`,
		`INSERT INTO message VALUES ('m1','ses_demo1',1000,'{"role":"user"}'),('m2','ses_demo1',2000,'{"role":"assistant"}')`,
		`INSERT INTO part VALUES ('p1','m1','ses_demo1',1000,'{"type":"text","text":"Please sketch the harbour lighthouse plan"}'),
			('p2','m2','ses_demo1',2000,'{"type":"reasoning","text":"hidden"}'),
			('p3','m2','ses_demo1',2001,'{"type":"text","text":"Drafting the lighthouse plan now"}'),
			('p4','m2','ses_demo1',2002,'{"type":"tool","tool":"write","state":{"input":{"path":"plan.md"}}}')`,
	}
	if version == 2 {
		stmts = []string{
			`CREATE TABLE session_v2 (id TEXT)`,
			`CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`,
			`CREATE TABLE session_part (id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, ordinal INTEGER, data TEXT)`,
			`INSERT INTO session_v2 VALUES ('ses_demo1')`,
			`INSERT INTO session_message VALUES ('m1','ses_demo1','user',1000,'{"text":"Please sketch the harbour lighthouse plan"}'),('m2','ses_demo1','assistant',2000,'{"content":[{"type":"tool","name":"write","state":{"input":{"path":"plan.md"}}}]}')`,
			`INSERT INTO session_part VALUES ('p1','m2','ses_demo1',2000,0,'{"type":"text","text":"Drafting the lighthouse plan now"}')`,
		}
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("build store: %v\n%s", err, s)
		}
	}
	return home
}

func TestOpenCodeStores(t *testing.T) {
	want := []Entry{
		{Role: "user", Text: "Please sketch the harbour lighthouse plan", At: time.UnixMilli(1000).UTC()},
		{Role: "assistant", Text: "Drafting the lighthouse plan now", At: time.UnixMilli(2000).UTC()},
		{Role: "tool", Tool: "write", Text: `{"path":"plan.md"}`, At: time.UnixMilli(2000).UTC()},
	}
	r, _ := For("opencode")
	for _, version := range []int{1, 2} {
		home := opencodeStore(t, version)
		chat := registry.Chat{Engine: "opencode", SessionID: "ses_demo", Home: home}
		src, err := r.Open(chat)
		if err != nil {
			t.Fatalf("v%d Open: %v", version, err)
		}
		got, next, err := src.Entries(0)
		if err != nil || next != 3 || (version == 1 && len(got) != 3) || !equalEntries(got, want) && version == 1 {
			t.Errorf("v%d entries %+v next %d err %v; want %+v", version, got, next, err, want)
		}
		if version == 2 && (len(got) != 3 || got[0].Text != want[0].Text || got[1].Text != want[1].Text || got[2].Tool != "write") {
			t.Errorf("v2 entries %+v; want %+v", got, want)
		}
		path, err := r.Locate(home, "ses_demo1")
		if err != nil || path != filepath.Join(home, "opencode.db") {
			t.Errorf("v%d Locate = %q, %v", version, path, err)
		}
		if _, err := r.Locate(home, "ses_other"); !errors.Is(err, ErrNotFound) {
			t.Errorf("v%d Locate of an unknown session: %v; want ErrNotFound", version, err)
		}
		hits, err := r.Find(home, "Please sketch the harbour lighthouse plan")
		if err != nil || len(hits) != 1 || hits[0].SessionID != "ses_demo1" || hits[0].Hits != 1 {
			t.Errorf("v%d Find = %+v, %v; want one hit on ses_demo1", version, hits, err)
		}
		if hits, err := r.Find(home, "a sentence the store never held"); err != nil || len(hits) != 0 {
			t.Errorf("v%d Find of a stranger = %+v, %v; want nothing, no error", version, hits, err)
		}
	}
}

// An assistant message still being written is held back until it completes:
// a follow cursor must never pass its parts at a partial length.
func TestOpenCodeHoldsBackAStreamingAnswer(t *testing.T) {
	home := opencodeStore(t, 1)
	db, err := sql.Open("sqlite", filepath.Join(home, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, _ := For("opencode")
	src, err := r.Open(registry.Chat{Engine: "opencode", SessionID: "ses_demo", Home: home})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		data     string
		wantNext int
	}{
		{`{"role":"assistant","time":{"created":2000}}`, 1},
		{`{"role":"assistant","time":{"created":2000,"completed":2500}}`, 3},
	} {
		if _, err := db.Exec(`UPDATE message SET data = ? WHERE id = 'm2'`, step.data); err != nil {
			t.Fatal(err)
		}
		got, next, err := src.Entries(0)
		if err != nil || next != step.wantNext || len(got) != step.wantNext {
			t.Errorf("assistant data %s: entries %+v next %d err %v; want %d entries", step.data, got, next, err, step.wantNext)
		}
	}
}

func TestOpenCodeFindStoreStates(t *testing.T) {
	r, _ := For("opencode")
	missing := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(missing, "data"))
	if hits, err := r.Find(missing, "Please sketch the harbour lighthouse plan"); hits != nil || err != nil {
		t.Errorf("missing store: %+v, %v; want nil, nil", hits, err)
	}
	corrupt := t.TempDir()
	os.WriteFile(filepath.Join(corrupt, "opencode.db"), []byte("this is not a database file at all, just text"), 0o644)
	if _, err := r.Find(corrupt, "Please sketch the harbour lighthouse plan"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("corrupt store: error %v; want a read error, never 'no match'", err)
	}
}

func TestWindowSeparatesDistantMatches(t *testing.T) {
	var out bytes.Buffer
	w := &window{filter: regexp.MustCompile("^hit"), margin: 1, out: &out}
	for _, l := range []string{"a", "b", "hit1", "c", "d", "e", "f", "hit2", "g", "h"} {
		w.add(l)
	}
	want := "b\nhit1\nc\n--\nf\nhit2\ng\n"
	if out.String() != want {
		t.Errorf("window output %q; want %q", out.String(), want)
	}
}
