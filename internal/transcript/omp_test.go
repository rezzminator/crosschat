package transcript

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/registry"
)

const (
	ompFixtureHome = "testdata/omp"
	ompFixtureID   = "01a20000-0000-7000-8000-000000000001"
	ompFixture     = ompFixtureHome + "/sessions/-work-pier/2026-01-02T03-04-05-000Z_" + ompFixtureID + ".jsonl"
)

func TestOmpSessionFile(t *testing.T) {
	at := parseTime
	want := []Entry{
		{Role: "user", Text: "Please paint the pier green", At: at("2026-01-02T03:04:06.000Z")},
		{Role: "assistant", Text: "Looking at the pier", At: at("2026-01-02T03:04:07.000Z")},
		{Role: "tool", Tool: "bash", Text: `{"command":"ls"}`, At: at("2026-01-02T03:04:07.000Z")},
		{Role: "assistant", Text: "The pier is green", At: at("2026-01-02T03:04:09.000Z")},
		{Role: "tool", Tool: "!", Text: "git status", At: at("2026-01-02T03:04:10.000Z")},
		{Role: "user", Text: "/skill:varnish twice", At: at("2026-01-02T03:04:11.000Z")},
		{Role: "assistant", Text: "[turn aborted: interrupted]", At: at("2026-01-02T03:04:12.000Z")},
	}
	src, engine, err := OpenPath(ompFixture)
	if err != nil || engine != "omp" {
		t.Fatalf("OpenPath = engine %q, %v; want omp", engine, err)
	}
	if got, next, err := src.Entries(0); err != nil || next != len(want) || !equalEntries(got, want) {
		t.Errorf("entries\n got %+v (next %d, %v)\nwant %+v", got, next, err, want)
	}

	r, err := For("omp")
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{ompFixtureID: ompFixture, ompFixtureID[:9]: ompFixture, "02": "", "Painter": ""} { // Painter: a sub-agent
		if got, err := r.Locate(ompFixtureHome, id); got != want || (want == "") != errors.Is(err, ErrNotFound) {
			t.Errorf("Locate(%q) = %q, %v; want %q", id, got, err, want)
		}
	}
	hits, err := r.Find(ompFixtureHome, "Please paint the pier green")
	if err != nil || len(hits) != 1 || hits[0].SessionID != ompFixtureID || hits[0].Engine != "omp" { // the sub-agent holds it too
		t.Errorf("Find = %+v, %v; want the one session", hits, err)
	}

	f, err := r.Facts(registry.Chat{Engine: "omp", SessionID: ompFixtureID, Home: ompFixtureHome})
	f.Newest = Entry{}
	if want := (Facts{Prompt: "/skill:varnish twice", PromptAt: ms(t, "2026-01-02T03:04:11Z"), Answer: "The pier is green", AnswerAt: ms(t, "2026-01-02T03:04:09Z"),
		Turn: TurnEnded, Directory: "/work/pier", Model: "p/m-2", Effort: "auto", ContextTokens: 700}); err != nil || f != want {
		t.Errorf("Facts =\n %+v, %v\nwant\n %+v", f, err, want)
	}
}

func TestOmpHeadNamesTheSession(t *testing.T) {
	session := `{"type":"session","id":"s1","cwd":"/work/pier","title":"Old","titleSource":"user"}` + "\n"
	for _, row := range []struct {
		name, body string
		want       OMPMeta
		err        string
	}{
		{"the title kept in place wins", `{"type":"title","title":"Pier","source":"auto"}` + "\n" + session, OMPMeta{"s1", "/work/pier", "Pier", false}, ""},
		{"an empty one leaves the session's own", `{"type":"title","title":""}` + "\n" + session, OMPMeta{"s1", "/work/pier", "Old", true}, ""},
		{"an older file has none", strings.TrimSpace(session), OMPMeta{"s1", "/work/pier", "Old", true}, ""},
		{"another engine's file", `{"type":"user","message":{"content":"hi"}}` + "\n", OMPMeta{}, "its head names no session"},
		{"an empty file", "", OMPMeta{}, "EOF"},
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(row.body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadOMPMeta(path)
		if got != row.want || (err == nil) != (row.err == "") || err != nil && !strings.Contains(err.Error(), row.err) {
			t.Errorf("%s: %+v, %v; want %+v, %q", row.name, got, err, row.want, row.err)
		}
	}
}

func TestOmpMainSessionOfAFile(t *testing.T) {
	root := "/h/sessions/-work-pier/2026-01-02T03-04-05-000Z_" + ompFixtureID
	for path, want := range map[string]string{
		root + ".jsonl": ompFixtureID, root + "/Painter.jsonl": ompFixtureID, root + "/Painter/Brush.jsonl": ompFixtureID, "/h/other.jsonl": "", "": "",
	} {
		if got := OMPMainSession(path); got != want {
			t.Errorf("OMPMainSession(%q) = %q; want %q", path, got, want)
		}
	}
}

func TestTurnsOfAnOmpSession(t *testing.T) {
	user := func(attribution, text string) string {
		return `{"type":"message","message":{"role":"user","attribution":"` + attribution + `","content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
	}
	said := func(stop, text string) string {
		return `{"type":"message","message":{"role":"assistant","stopReason":"` + stop + `","errorMessage":"why","content":[{"type":"text","text":"` + text + `"}]}}` + "\n"
	}
	body := user("agent", "mail: ask me") + said("toolUse", "looking") + said("stop", "a1") + user("user", "more") + user("agent", "a report") +
		`{"type":"message","message":{"role":"developer","content":[{"type":"text","text":"ask me"}]}}` + "\n" +
		`{"type":"custom_message","customType":"async-result","attribution":"agent","content":"ask me"}` + "\n" +
		said("error", "") + said("aborted", "half") + said("stop", "")
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := OpenTurns(registry.Chat{Engine: "omp", SessionID: "s", TranscriptPath: path}, "ask me\n")
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := src.Entries(0)
	want := []string{"sent: ", "assistant: a1", "user: more", "assistant error: why", "assistant none: the turn was interrupted before it answered", "assistant none: the turn ended with no answer"}
	if err != nil || !slices.Equal(marks(got), want) {
		t.Errorf("turns = %q, %v; want %q", marks(got), err, want)
	}
}
