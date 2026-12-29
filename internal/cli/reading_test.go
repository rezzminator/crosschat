package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

const (
	sessionID  = "aaaaaaaa-1111-2222-3333-444444444444"
	threadID   = "bbbbbbbb-1111-2222-3333-444444444444"
	rolloutRel = "sessions/2026/01/02/rollout-2026-01-02T03-04-05-" + threadID + ".jsonl"
)

// readingWorld jails the engine homes under a temp directory holding the
// transcript fixtures and records a running claude chat "reader", an ended
// claude chat "closed" and a codex chat "coder".
type readingWorld struct{ claudeHome, codexHome, claudeFile, rollout string }

func newReadingWorld(t *testing.T) readingWorld {
	t.Helper()
	root := t.TempDir()
	w := readingWorld{claudeHome: filepath.Join(root, "claude"), codexHome: filepath.Join(root, "codex")}
	copyFixture := func(from, to string) string {
		raw, err := os.ReadFile(filepath.Join("..", "transcript", "testdata", from))
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.WriteFile(to, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		return to
	}
	w.claudeFile = copyFixture("claude/projects/-work-demo/"+sessionID+".jsonl", filepath.Join(w.claudeHome, "projects", "-work-demo", sessionID+".jsonl"))
	w.rollout = copyFixture("codex/"+rolloutRel, filepath.Join(w.codexHome, rolloutRel))
	t.Setenv("CROSSCHAT_STATE", filepath.Join(root, "state"))
	t.Setenv("CLAUDE_CONFIG_DIR", w.claudeHome)
	t.Setenv("CODEX_HOME", w.codexHome)
	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(root, "opencode"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))

	ctx := context.Background()
	reg, err := open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for i, e := range []registry.Event{
		{Kind: registry.Start, Engine: "claude", SessionID: sessionID, Name: "reader", NameSource: "user", Home: w.claudeHome, Directory: "/work/demo", TranscriptPath: w.claudeFile, HostPID: os.Getpid(), HostStart: hostStart(t)},
		{Kind: registry.Start, Engine: "claude", SessionID: "dddddddd-1111-2222-3333-444444444444", Name: "closed", NameSource: "user", Home: w.claudeHome, Directory: "/work/demo", TranscriptPath: w.claudeFile},
		{Kind: registry.Start, Engine: "codex", SessionID: threadID, Name: "coder", NameSource: "user", Home: w.codexHome, Directory: "/work/demo"},
	} {
		e.At = at.Add(time.Duration(i) * time.Minute)
		if _, err := reg.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: "dddddddd-1111-2222-3333-444444444444", Source: "exit", At: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestReadingVerbs(t *testing.T) {
	w := newReadingWorld(t)
	excerpt := filepath.Join(t.TempDir(), "excerpt.txt")
	os.WriteFile(excerpt, []byte("Drafting the lighthouse plan now\n"), 0o644)
	stranger := filepath.Join(t.TempDir(), "stranger.txt")
	os.WriteFile(stranger, []byte("a sentence no transcript ever held\n"), 0o644)
	blank := filepath.Join(t.TempDir(), "blank.txt")
	os.WriteFile(blank, []byte(" \n"), 0o644)
	saved := filepath.Join(t.TempDir(), "saved.md")
	emptyFile := filepath.Join(t.TempDir(), "empty.jsonl")
	os.WriteFile(emptyFile, nil, 0o644)

	const stored = "cccccccc-1111-2222-3333-444444444444"
	elsewhere := filepath.Join(w.claudeHome, "projects", "-other", stored+".jsonl")
	raw := []byte(`{"type":"user","timestamp":"2026-01-02T03:04:11Z","message":{"role":"user","content":"Only elsewhere"}}` + "\n")
	os.MkdirAll(filepath.Dir(elsewhere), 0o755)
	if err := os.WriteFile(elsewhere, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name   string
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{"read last entry of a chat", []string{"read", "reader"}, 0, "user: Now add a \"foghorn\" section\n", ""},
		{"read tail by path", []string{"read", w.claudeFile, "--tail", "2"}, 0, "tool Write: {\"file_path\":\"plan.md\",\"content\":\"a < b\"}\n\nuser: Now add a \"foghorn\" section\n", ""},
		{"read condensed", []string{"read", "reader", "--tail", "3", "--condensed"}, 0, "A Drafting the lighthouse plan now\nT Write|{\"file_path\":\"plan.md\",\"content\":\"a < b\"}\nU Now add a \"foghorn\" section\n", ""},
		{"read json", []string{"read", "reader", "--json"}, 0, "[\n  {\n    \"role\": \"user\",\n    \"text\": \"Now add a \\\"foghorn\\\" section\",\n    \"at\": \"2026-01-02T03:04:11Z\"\n  }\n]\n", ""},
		{"read a codex chat", []string{"read", "coder", "--tail", "1"}, 0, "assistant: The lighthouse plan is drafted\n", ""},
		{"read an empty transcript", []string{"read", emptyFile}, 0, "", ""},
		{"read an empty transcript as json", []string{"read", emptyFile, "--json"}, 0, "[]\n", ""},
		{"read unknown chat", []string{"read", "nobody"}, 4, "", "crosschat: no chat matches \"nobody\"\n"},
		{"read bad tail", []string{"read", "reader", "--tail", "0"}, 2, "", "crosschat read: --tail wants a number from 1, got \"0\"\n"},
		{"stream drained", []string{"stream", "reader", "--from-start", "--no-follow", "--filter", "foghorn", "--margin", "1"}, 0, "T Write|{\"file_path\":\"plan.md\",\"content\":\"a < b\"}\nU Now add a \"foghorn\" section\n", ""},
		{"stream a path raw", []string{"stream", w.claudeFile, "--from-start", "--no-follow", "--raw", "--filter", "^assistant"}, 0, "assistant Drafting the lighthouse plan now\n", ""},
		{"stream of an ended chat", []string{"stream", "closed", "--from-start", "--filter", "^U Now"}, 3, "U Now add a \"foghorn\" section\n", "crosschat: the chat has ended\n"},
		{"stream bad filter", []string{"stream", "reader", "--filter", "("}, 2, "", "crosschat stream: --filter: error parsing regexp: missing closing ): `(`\n"},
		{"find a hit", []string{"find", excerpt}, 0, "claude\t" + sessionID + "\treader\t" + w.claudeFile + "\n", ""},
		{"find no match", []string{"find", stranger}, 1, "", "crosschat: no match\n"},
		{"find empty excerpt", []string{"find", blank}, 2, "", "crosschat find: the excerpt file is empty\n"},
		{"history by prefix", []string{"history", "aaaaaaaa", "2"}, 0, w.claudeFile + "\n2026-01-02 03:04:09 assistant: Drafting the lighthouse plan now\n2026-01-02 03:04:11 user: Now add a \"foghorn\" section\n", ""},
		{"history by path", []string{"history", w.rollout, "1"}, 0, w.rollout + "\n2026-01-02 03:04:12 assistant: The lighthouse plan is drafted\n", ""},
		{"history of a session only the store holds", []string{"history", "bbbbbbbb-1111"}, 0, w.rollout + "\n2026-01-02 03:04:08 user: Please sketch the harbour lighthouse plan\n2026-01-02 03:04:12 assistant: The lighthouse plan is drafted\n", ""},
		{"history in its project", []string{"history", "aaaaaaaa", "1", "--project", "-work-demo"}, 0, w.claudeFile + "\n2026-01-02 03:04:11 user: Now add a \"foghorn\" section\n", ""},
		{"history outside its project", []string{"history", "aaaaaaaa", "--project", "-other"}, 4, "", "crosschat: no chat matches \"aaaaaaaa\"\n"},
		{"history of a stored session in its project", []string{"history", stored, "1", "--project", "-other"}, 0, elsewhere + "\n2026-01-02 03:04:11 user: Only elsewhere\n", ""},
		{"history of a stored session in another project", []string{"history", stored, "--project", "-work-demo"}, 4, "", "crosschat: no chat matches \"" + stored + "\"\n"},
		{"history of a codex session ignores the project", []string{"history", "bbbbbbbb-1111", "1", "--project", "-other"}, 0, w.rollout + "\n2026-01-02 03:04:12 assistant: The lighthouse plan is drafted\n", ""},
		{"history project is one folder name", []string{"history", "aaaaaaaa", "--project", "*"}, 2, "", "crosschat history: --project takes one folder name, got \"*\"\n"},
		{"save a transcript", []string{"save", saved + ".path", "--transcript", w.claudeFile}, 0, "saved 4 entries of " + w.claudeFile + " to " + saved + ".path\n", ""},
		{"history unknown", []string{"history", "eeeeeeee"}, 4, "", "crosschat: no chat matches \"eeeeeeee\"\n"},
		{"save a chat", []string{"save", saved, "--chat", "reader"}, 0, "saved 4 entries of reader to " + saved + "\n", ""},
		{"save without a chat", []string{"save", saved}, 1, "", "crosschat: save: chat is required (a shell is not a chat)\n"},
		{"recover a claude chat", []string{"recover", sessionID}, 1, "", "crosschat recover: only Codex rollouts are rebuilt; resume this chat with: claude --resume " + sessionID + "\n"},
		{"recover a rollout", []string{"recover", threadID}, 0, "recovered " + threadID + "\nrollout: " + w.rollout + "\nfolder: " + filepath.Join(w.codexHome, "recovered-"+threadID) + "\nmessages: 2\ncarried through compaction: 1\nmalformed lines: 1\n", ""},
	}
	for _, s := range steps {
		code, out, errOut := runCLI(t, "", s.args...)
		if code != s.code || out != s.stdout || errOut != s.stderr {
			t.Errorf("%s: crosschat %s\n got %d\nstdout %q\nstderr %q\nwant %d\nstdout %q\nstderr %q", s.name, strings.Join(s.args, " "), code, out, errOut, s.code, s.stdout, s.stderr)
		}
	}
	got, _ := os.ReadFile(saved)
	if !strings.HasPrefix(string(got), "# Chat reader\n\n- engine: claude\n- session: "+sessionID+"\n") {
		t.Errorf("saved file starts %q; want the chat header", got)
	}
}

func TestFindJSONListsHitsAndUnreadStores(t *testing.T) {
	w := newReadingWorld(t)
	excerpt := filepath.Join(t.TempDir(), "excerpt.txt")
	os.WriteFile(excerpt, []byte("Drafting the lighthouse plan now\n"), 0o644)
	// a claude home the registry names nowhere, searched only when asked
	also := filepath.Join(t.TempDir(), "also")
	copied := filepath.Join(also, "projects", "-elsewhere", "eeeeeeee-1111-2222-3333-444444444444.jsonl")
	os.MkdirAll(filepath.Dir(copied), 0o755)
	if err := os.WriteFile(copied, []byte(`{"type":"assistant","timestamp":"2026-03-04T05:06:07Z","message":{"role":"assistant","content":"Drafting the lighthouse plan now"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hit := `{"engine":"claude","session_id":"` + sessionID + `","address":"reader","path":"` + w.claudeFile + `","hits":1,"needles":1,"first":"2026-01-02T03:04:05Z","last":"2026-01-02T03:04:11Z"}`
	other := `{"engine":"claude","session_id":"eeeeeeee-1111-2222-3333-444444444444","address":"-","path":"` + copied + `","hits":1,"needles":1,"first":"2026-03-04T05:06:07Z","last":"2026-03-04T05:06:07Z"}`
	compact := func(out string) string {
		var b bytes.Buffer
		if err := json.Compact(&b, []byte(out)); err != nil {
			t.Fatalf("not JSON: %q: %v", out, err)
		}
		return b.String()
	}
	code, out, errOut := runCLI(t, "", "find", excerpt, "--json")
	if want := `{"hits":[` + hit + `],"unread":[]}`; code != 0 || compact(out) != want || errOut != "" {
		t.Errorf("find --json = %d, %q\n got %s\nwant %s", code, errOut, out, want)
	}
	code, out, errOut = runCLI(t, "", "find", excerpt, "--json", "--also-home", also, "--also-home", w.claudeHome)
	if want := `{"hits":[` + hit + `,` + other + `],"unread":[]}`; code != 0 || compact(out) != want || errOut != "" {
		t.Errorf("find --also-home = %d, %q\n got %s\nwant %s", code, errOut, out, want)
	}
	// a default home written uncleanly is still searched once
	t.Setenv("CLAUDE_CONFIG_DIR", w.claudeHome+"/")
	code, out, errOut = runCLI(t, "", "find", excerpt, "--json", "--also-home", w.claudeHome)
	if want := `{"hits":[` + hit + `],"unread":[]}`; code != 0 || compact(out) != want {
		t.Errorf("find --also-home of the default home = %d, %q\n got %s\nwant %s", code, errOut, out, want)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", w.claudeHome)
	// an excerpt over the message limit is still searched
	big := filepath.Join(t.TempDir(), "big.txt")
	os.WriteFile(big, []byte("a sentence no transcript ever held\n"+strings.Repeat("filler line of the pasted excerpt\n", 9000)), 0o644)
	code, out, errOut = runCLI(t, "", "find", big, "--json")
	if code != 1 || compact(out) != `{"hits":[],"unread":[]}` || errOut != "crosschat: no match\n" {
		t.Errorf("find with no match = %d, %q, %q; want empty hits and exit 1", code, out, errOut)
	}
	store := filepath.Join(os.Getenv("OPENCODE_CONFIG_DIR"), "opencode.db")
	os.MkdirAll(filepath.Dir(store), 0o755)
	os.WriteFile(store, []byte("this is not a database file at all, just text"), 0o644)
	code, out, _ = runCLI(t, "", "find", excerpt, "--json")
	var d struct {
		Unread []struct{ Engine, Path, Error string } `json:"unread"`
	}
	if err := json.Unmarshal([]byte(out), &d); code != 0 || err != nil || len(d.Unread) != 1 || d.Unread[0].Engine != "opencode" || d.Unread[0].Path != filepath.Dir(store) || d.Unread[0].Error == "" {
		t.Errorf("find --json with a corrupt store = %d, %q; want one unread opencode store", code, out)
	}
}

func TestSaveWithoutAChatSavesTheCallingOne(t *testing.T) {
	newReadingWorld(t)
	t.Setenv("CROSSCHAT_SESSION", sessionID)
	saved := filepath.Join(t.TempDir(), "mine.md")
	code, out, errOut := runCLI(t, "", "save", saved)
	if code != 0 || out != "saved 4 entries of reader to "+saved+"\n" {
		t.Errorf("save from a chat's shell = %d, %q, %q; want its own 4 entries", code, out, errOut)
	}
}

func TestOpenHereAsksForThisTerminal(t *testing.T) {
	newReadingWorld(t)
	code, out, errOut := runCLI(t, "", "open", "closed", "--here", "--json")
	var d struct {
		Run []string `json:"run"`
	}
	if err := json.Unmarshal([]byte(out), &d); code != 0 || err != nil || strings.Join(d.Run, " ") != "claude --resume dddddddd-1111-2222-3333-444444444444" {
		t.Fatalf("open --here = %d, %q, %q; want the resume command for this terminal", code, out, errOut)
	}
}

// A terminal that cannot become the chat still says which chat it was.
func TestOpenSaysWhichChatWhenItsExecFails(t *testing.T) {
	newReadingWorld(t)
	savedExec, savedTerm := execHere, onTerminal
	defer func() { execHere, onTerminal = savedExec, savedTerm }()
	execHere = func([]string, string, []string) error { return errors.New("no such engine") }
	onTerminal = func(env) bool { return true }
	code, out, errOut := runCLI(t, "", "open", "closed", "--here")
	if code != 1 || !strings.Contains(out, `"closed"`) || !strings.HasSuffix(errOut, "no such engine\n") {
		t.Errorf("open over a failing exec = %d, stdout %q, stderr %q; want 1, the chat, the exec's error", code, out, errOut)
	}
}

// new --here makes this process the engine, whatever stdout is: the chat is on record under this process, with a
// named variable's value read here, and an engine that cannot run leaves no running chat.
func TestNewHereBecomesTheEngine(t *testing.T) {
	newReadingWorld(t)
	t.Setenv("FROM_HERE", "a value")
	saved := execHere
	defer func() { execHere = saved }()
	var ran []string
	var row registry.Chat
	execHere = func(argv []string, dir string, env []string) error {
		ran = append(slices.Clone(argv), dir)
		if !slices.Contains(env, "FROM_HERE=a value") || !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "CROSSCHAT_CHAT=") }) {
			t.Errorf("the engine's environment misses FROM_HERE or CROSSCHAT_CHAT")
		}
		reg, err := open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer reg.Close()
		if found, err := reg.ByName(context.Background(), "typed"); err != nil || len(found) != 1 {
			t.Errorf("chats named typed = %d, %v; want 1", len(found), err)
		} else {
			row = found[0]
		}
		return errors.New("no such engine")
	}
	dir := t.TempDir()
	code, out, errOut := runCLI(t, "", "new", "--here", "--name", "typed", "--directory", dir, "--env", "FROM_HERE", "--first", "-c", "--first", "fix it", "--", "--x")
	if want := []string{"claude", "-n", "typed", "--x", "-c", "fix it", dir}; !slices.Equal(ran, want) || out != "" || code != 1 || !strings.HasSuffix(errOut, " here: no such engine\n") {
		t.Errorf("new --here ran %q = %d, stdout %q, stderr %q; want %q, 1, nothing, the engine's error", ran, code, out, errOut, want)
	}
	if row.HostPID != os.Getpid() || row.State != registry.StateIdle {
		t.Errorf("the chat at its start is %s under process %d; want idle under %d", row.State, row.HostPID, os.Getpid())
	}
	if _, listed, _ := runCLI(t, "", "ls", "--json"); strings.Contains(listed, "typed") {
		t.Errorf("a chat whose engine never ran still runs: %s", listed)
	}
}

func TestFindSaysWhenAStoreCannotBeRead(t *testing.T) {
	w := newReadingWorld(t)
	store := filepath.Join(os.Getenv("OPENCODE_CONFIG_DIR"), "opencode.db")
	os.MkdirAll(filepath.Dir(store), 0o755)
	os.WriteFile(store, []byte("this is not a database file at all, just text"), 0o644)
	excerpt := filepath.Join(t.TempDir(), "excerpt.txt")
	os.WriteFile(excerpt, []byte("a sentence no transcript ever held\n"), 0o644)
	code, out, errOut := runCLI(t, "", "find", excerpt)
	if code != 1 || out != "" || !strings.Contains(errOut, "opencode store in "+filepath.Dir(store)) || !strings.HasSuffix(errOut, "crosschat: no match found, but not every store could be read\n") {
		t.Errorf("find with a corrupt store = %d\nstdout %q\nstderr %q\nwant 1, no stdout, a store error and 'not every store could be read'", code, out, errOut)
	}
	os.WriteFile(excerpt, []byte("Drafting the lighthouse plan now\n"), 0o644)
	code, out, errOut = runCLI(t, "", "find", excerpt)
	if code != 0 || out != "claude\t"+sessionID+"\treader\t"+w.claudeFile+"\n" || !strings.Contains(errOut, "opencode store in") {
		t.Errorf("find with a hit and a corrupt store = %d\nstdout %q\nstderr %q\nwant 0, the hit, and the store error", code, out, errOut)
	}
}

// A registry that cannot be read leaves its homes unsearched, and the JSON says so.
func TestFindJSONNamesAnUnreadableRegistry(t *testing.T) {
	newReadingWorld(t)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(os.Getenv("CROSSCHAT_STATE"), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE chat SET born_at = 'never'"); err != nil {
		t.Fatal(err)
	}
	excerpt := filepath.Join(t.TempDir(), "excerpt.txt")
	os.WriteFile(excerpt, []byte("Drafting the lighthouse plan now\n"), 0o644)
	code, out, _ := runCLI(t, "", "find", excerpt, "--json")
	var d struct {
		Unread []struct{ Engine, Path, Error string } `json:"unread"`
	}
	if err := json.Unmarshal([]byte(out), &d); code != 0 || err != nil || len(d.Unread) != 1 || d.Unread[0].Path != "registry" || d.Unread[0].Engine != "" || d.Unread[0].Error == "" {
		t.Errorf("find --json with an unreadable registry = %d, %q; want one unread named registry", code, out)
	}
}

func hostStart(t *testing.T) string {
	t.Helper()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return start
}
