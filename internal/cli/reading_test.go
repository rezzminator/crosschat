package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func hostStart(t *testing.T) string {
	t.Helper()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return start
}
