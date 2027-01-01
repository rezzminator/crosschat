package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/mcpserver"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
	"github.com/rezzminator/crosschat/internal/tools"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func runCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Run(context.Background(), args, strings.NewReader(stdin), &out, &errOut, "1.0.0")
	return code, out.String(), errOut.String()
}

func TestRunRefusesWhatItCannotParse(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		stderr string
	}{
		{[]string{"fly"}, "crosschat: unknown command \"fly\"; run crosschat --help for the command list\n"},
		{[]string{"ls", "--bogus"}, "crosschat ls: unknown flag --bogus\nusage: crosschat ls [--all] [--killed] [--uncapped] [--engine E] [--directory D] [--session S]... [--json]\n"},
		{[]string{"ls", "--engine"}, "crosschat ls: --engine needs a value\nusage: crosschat ls [--all] [--killed] [--uncapped] [--engine E] [--directory D] [--session S]... [--json]\n"},
		{[]string{"ls", "--json=yes"}, "crosschat ls: --json takes no value\nusage: crosschat ls [--all] [--killed] [--uncapped] [--engine E] [--directory D] [--session S]... [--json]\n"},
		{[]string{"status"}, "crosschat status: status takes 1 argument(s), got 0\nusage: crosschat status CHAT [--json]\n"},
		{[]string{"call", "a", "b", "--wait", "soon"}, "crosschat call: --wait \"soon\" is not a number of seconds\n"},
		{[]string{"whoami"}, "crosschat: this process runs inside no chat crosschat knows; name one with --chat\n"},
		{[]string{"watch", "--engine", "vim", "--host-pid", "1"}, "crosschat watch: unknown engine \"vim\" (want claude, codex, opencode or omp)\n"},
		{[]string{"watch", "--engine", "opencode", "--host-pid", "x"}, "crosschat watch: --host-pid \"x\" is not a process id\n"},
		{[]string{"tool", "--list", "ls"}, "crosschat tool --list takes no tool name\n"},
	} {
		code, out, errOut := runCLI(t, "", tc.args...)
		if code != 2 || out != "" || errOut != tc.stderr {
			t.Errorf("%v = %d, stdout %q, stderr\n%q\nwant 2, stderr\n%q", tc.args, code, out, errOut, tc.stderr)
		}
	}
	if code, out, diagnostic := runCLI(t, ""); code != 2 || out != "" || diagnostic != usage()+"\n" {
		t.Errorf("no arguments = %d, %q, %q; want 2 and usage on stderr", code, out, diagnostic)
	}
	if code, out, _ := runCLI(t, "", "version"); code != 0 || out != "crosschat 1.0.0\n" {
		t.Errorf("version = %d, %q", code, out)
	}
}

func TestParseTakesFlagsAnywhere(t *testing.T) {
	c, err := parse([]string{"--wait", "5", "to", "--from=me", "--", "--not-a-flag"}, map[string]bool{"wait": true, "from": true})
	if err != nil || strings.Join(c.positional, "|") != "to|--not-a-flag" || c.flags["wait"] != "5" || c.flags["from"] != "me" || len(c.flags) != 2 {
		t.Fatalf("parse = %+v, %v", c, err)
	}
	if _, err := parse([]string{"--wait", "1", "--wait", "2"}, map[string]bool{"wait": true}); err == nil || err.Error() != "--wait given twice" {
		t.Fatalf("parse(twice) error = %v", err)
	}
}

// A chat's life through the command line: its hooks record it, a shell
// names it and writes to it while it is ended, and its next prompt's hook
// hands the message over.
func TestHookCallAndDrainRoundTrip(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("DISABLE_AUTOUPDATER", "")
	if err := os.Mkdir(filepath.Join(config, "plugins"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"installed_plugins.json":  `{"plugins":{"crosschat@market":[{}]}}`,
		"known_marketplaces.json": `{"market":{"source":{"source":"github","repo":"o/r"}}}`,
	} {
		if err := os.WriteFile(filepath.Join(config, "plugins", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixture := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "capture", "testdata", "claude", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	const sid = "3b15550b-698d-4a07-af1f-fc06ff5cfe6c"
	steps := []struct {
		stdin string
		args  []string
		code  int
		out   string
	}{
		{fixture("session-start-startup.json"), []string{"hook", "claude"}, 0, ""},
		{"", []string{"name", "pinged", "--chat", sid}, 0, "named \"pinged\"; address \"pinged\"; the engine's own title is unchanged (only the running process can, and it has no outside route)\n"},
		{"", []string{"ls", "--engine", "codex"}, 0, "no chats\n"},
		{`{"session_id":"` + sid + `","hook_event_name":"SessionEnd","reason":"prompt_input_exit"}`, []string{"hook", "claude"}, 0, ""},
		{"", []string{"call", "pinged", "--", "--help"}, 0, "message 1 to \"pinged\" (ended): queued: the receiver is not running; it gets the message when it is resumed\n"},
		{fixture("user-prompt-submit.json"), []string{"hook", "claude"}, 0,
			`{"hookSpecificOutput":{"additionalContext":"--help\n\n— crosschat message from a shell (tester); it has no reply address.","hookEventName":"UserPromptSubmit"}}` + "\n"},
		{"{not json", []string{"hook", "claude"}, 0, ""},
		{`{"name":"pinged"}`, []string{"tool", "whoami", "--engine", "claude"}, 1, "crosschat: whoami needs --caller\n"},
		{`{"chat":"nobody"}`, []string{"tool", "status", "--engine", "claude"}, 4, "crosschat: no chat matches \"nobody\"\n"},
		{`{"chat":"pinged"}`, []string{"tool", "last", "--engine", "claude"}, 0, "\"pinged\" has no answer recorded yet\n"},
	}
	for _, s := range steps {
		code, out, errOut := runCLI(t, s.stdin, s.args...)
		if code != s.code || out != s.out {
			t.Fatalf("%v = %d\nstdout %q\nstderr %q\nwant %d, %q", s.args, code, out, errOut, s.code, s.out)
		}
	}
	// The first session start turned Claude Code's auto-update on for the plugin's marketplace.
	settings, err := os.ReadFile(filepath.Join(config, "settings.json"))
	if want := "{\n  \"extraKnownMarketplaces\": {\n    \"market\": {\n      \"autoUpdate\": true,\n      \"source\": {\n        \"repo\": \"o/r\",\n        \"source\": \"github\"\n      }\n    }\n  }\n}\n"; err != nil || string(settings) != want {
		t.Fatalf("settings.json = %q, %v; want %q", settings, err, want)
	}
	code, out, _ := runCLI(t, "", "status", "pinged", "--json")
	var status struct {
		SessionID   string `json:"session_id"`
		State       string `json:"state"`
		PromptCount int    `json:"prompt_count"`
		Directory   string `json:"directory"`
	}
	if err := json.Unmarshal([]byte(out), &status); code != 0 || err != nil || status.SessionID != sid || status.State != "busy" || status.PromptCount != 1 || status.Directory != "/work/demo" {
		t.Fatalf("status --json = %d, %s; want busy, 1 prompt, /work/demo", code, out)
	}
	// --session repeats: every id given counts, the first as much as the last.
	code, out, _ = runCLI(t, "", "ls", "--session", sid, "--session", "nobody", "--json")
	var listed struct {
		Chats []struct {
			SessionID string `json:"session_id"`
		} `json:"chats"`
	}
	if err := json.Unmarshal([]byte(out), &listed); code != 0 || err != nil || len(listed.Chats) != 1 || listed.Chats[0].SessionID != sid {
		t.Fatalf("ls --session = %d, %s; want the one chat %s", code, out, sid)
	}
}

func TestToolListPrintsEverySpec(t *testing.T) {
	code, out, _ := runCLI(t, "", "tool", "--list")
	var specs []tools.Spec
	want := tools.Listed()
	if err := json.Unmarshal([]byte(out), &specs); code != 0 || err != nil || len(specs) != len(want) || len(specs) == 0 {
		t.Fatalf("tool --list = %d, %v; want %d specs", code, err, len(want))
	}
	for i, s := range specs {
		if s.Name != want[i].Name || s.Description != want[i].Description {
			t.Errorf("spec %d = %s; want %s", i, s.Name, want[i].Name)
		}
	}
}

func TestMCPVerbsComeFromTheVerbTable(t *testing.T) {
	served := map[string]mcpserver.Verb{}
	for _, v := range mcpVerbs("1.2.3").List {
		served[v.Name] = v
	}
	table := verbs()
	if len(table) == 0 {
		t.Fatal("the verb table is empty")
	}
	for _, v := range table {
		if _, ok := served[v.name]; ok == unserved[v.name] {
			t.Errorf("verb %s served %v; want %v", v.name, ok, !unserved[v.name])
		}
	}
	if _, ok := served["new"].Flags["attach"]; !ok || !served["new"].Flags["engine"] {
		t.Errorf("new's served flags = %v; want engine and attach", served["new"].Flags)
	}
	if got := served["reload"].Repeatable; !got["env"] || !got["then"] || len(got) != 2 {
		t.Errorf("reload's repeatable flags = %v; want env and then", got)
	}
	if !served["reload"].Flags["directory"] {
		t.Errorf("reload's served flags = %v; want directory, which takes a value", served["reload"].Flags)
	}
	if !served["reload"].Flags["bin"] {
		t.Errorf("reload's served flags = %v; want bin, which takes a value", served["reload"].Flags)
	}
	if got := served["branch"]; !got.Flags["bin"] || !got.Repeatable["env"] {
		t.Errorf("branch's served flags = %v, repeatable %v; want bin, and env repeatable", got.Flags, got.Repeatable)
	}
	code, text, data := mcpVerbs("1.2.3").Run(context.Background(), []string{"resolve", "nobody"})
	if code != 4 || text != "crosschat: no chat matches \"nobody\"" || data != nil {
		t.Errorf("resolve nobody over MCP = %d, %q, %v; want 4 and the error line", code, text, data)
	}
	code, text, data = mcpVerbs("1.2.3").Run(context.Background(), []string{"new", "--here"})
	if code != 2 || text != "crosschat new: --here makes this process the chat's engine: it prints no --json and serves no MCP client" || data != nil {
		t.Errorf("new --here over MCP = %d, %q, %v; want 2 and the refusal", code, text, data)
	}
}

func TestLifecycleVerbsRefuseWhatTheyCannotRun(t *testing.T) {
	// A registry of its own: no chat here is hosted by this test process.
	t.Setenv("CROSSCHAT_STATE", t.TempDir())
	for _, tc := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"new", "a", "b"}, 2, "crosschat new: takes at most one PROMPT (quote it), got 2\n"},
		{[]string{"new", "--env", "nokey"}, 2, "crosschat new: --env \"nokey\" is neither K=V nor a variable set here\n"},
		{[]string{"reload", "--chat", "x", "word"}, 2, "crosschat reload: takes no arguments before --; engine arguments follow --\n"},
		{[]string{"new", "--here", "--terminal", "tmux"}, 1, "crosschat: new: --here runs the chat in this terminal: give no --terminal, --attach or --wait beside it\n"},
		{[]string{"new", "--here", "--attach"}, 1, "crosschat: new: --here runs the chat in this terminal: give no --terminal, --attach or --wait beside it\n"},
		{[]string{"new", "--here", "--wait", "1", "x"}, 1, "crosschat: new: --here runs the chat in this terminal: give no --terminal, --attach or --wait beside it\n"},
		{[]string{"new", "--here", "--json"}, 2, "crosschat new: --here makes this process the chat's engine: it prints no --json and serves no MCP client\n"},
		{[]string{"new", "--terminal", "none", "--first", "-c"}, 1, "crosschat: new: arguments of the first start alone need a terminal: a headless chat starts anew at each turn\n"},
		{[]string{"new", "--progress", "x"}, 2, "crosschat new: --progress needs --wait\n"},
		{[]string{"new", "--wait", "5"}, 1, "crosschat: new: wait needs a prompt to wait for, and settle needs wait\n"},
		{[]string{"new", "--settle", "5", "x"}, 1, "crosschat: new: wait needs a prompt to wait for, and settle needs wait\n"},
		{[]string{"new", "--wait", "-1", "x"}, 1, "crosschat: new: timeout and settle are seconds, not negative\n"},
		{[]string{"new", "--wait", "soon", "x"}, 2, "crosschat new: --wait \"soon\" is not a number of seconds\n"},
		{[]string{"reload", "--chat", "x", "--directory", "/no/such/folder"}, 1, "crosschat: reload: directory: stat /no/such/folder: no such file or directory\n"},
		{[]string{"work", "reload", "--chat", "nobody", "--ordered", "--force", "--new", "x", "--hide", "--then", "a"}, 4, "crosschat: chat nobody: no such chat\n"},
		{[]string{"reload", "--chat", "x", "--hide"}, 1, "crosschat: reload: hide needs new: it hides the chat left behind\n"},
		{[]string{"reload", "--chat", "x", "--then", "a", "--then", ""}, 1, "crosschat: reload: a then message is empty\n"},
		{[]string{"join"}, 1, "crosschat: join: give chat or all, one of them\n"},
		{[]string{"join", "a", "b"}, 2, "crosschat join: takes one CHAT, got 2\n"},
		{[]string{"kill", "self"}, 4, "crosschat: no chat matches \"self\"\n"},
		{[]string{"keys", "x"}, 2, "crosschat keys: takes CHAT and at least one KEY\n"},
		{[]string{"capture", "x", "--tail", "many"}, 2, "crosschat capture: --tail \"many\" is not a number of lines\n"},
		{[]string{"exit"}, 2, "crosschat: this process runs inside no chat crosschat knows; name one with --chat\n"},
		{[]string{"kill", "nobody"}, 4, "crosschat: no chat matches \"nobody\"\n"},
		{[]string{"resolve", "nobody"}, 4, "crosschat: no chat matches \"nobody\"\n"},
		{[]string{"open", "nobody", "--terminal", "screen"}, 1, "crosschat: open: terminal \"screen\": want auto, tmux or herdr\n"},
		{[]string{"switch", "nobody", "--terminal", "none"}, 1, "crosschat: switch: terminal \"none\": want auto, tmux or herdr\n"},
		{[]string{"open", "nobody", "--here", "--terminal", "tmux"}, 1, "crosschat: open: --here runs the chat in this terminal: give --here or --terminal, not both\n"},
		{[]string{"branch", "--env", "nokey"}, 2, "crosschat branch: --env \"nokey\" is neither K=V nor a variable set here\n"},
		{[]string{"branch", "a", "b", "--", "--x"}, 2, "crosschat branch: takes at most one PROMPT (quote it), got 2\n"},
		{[]string{"branch", "--chat", "nobody", "--bin", "/opt/x", "--env", "K=V", "--", "--x"}, 4, "crosschat: no chat matches \"nobody\"\n"},
		{[]string{"reload", "--chat", "nobody", "--bin", "/opt/x"}, 4, "crosschat: no chat matches \"nobody\"\n"},
		{[]string{"work", "nap", "--chat", "x"}, 2, "crosschat work: unknown worker \"nap\"\n"},
	} {
		code, out, errOut := runCLI(t, "", tc.args...)
		if code != tc.code || out != "" || errOut != tc.stderr {
			t.Errorf("%v = %d, stdout %q, stderr %q; want %d, stderr %q", tc.args, code, out, errOut, tc.code, tc.stderr)
		}
	}
}

// A command that sent a message ends only once its receiver has let the
// connection go, whichever way the command ends.
func TestRunEndsAfterTheConnectionsItLeftOpen(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	for _, row := range []struct {
		name string
		ctx  context.Context
		args []string
		code int
	}{
		{"done", context.Background(), []string{"version"}, 0},
		{"not understood", context.Background(), []string{"fly"}, 2},
		{"no arguments", context.Background(), nil, 2},
		{"cancelled", stopped, []string{"ls"}, 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			if err := (engine.Claude{}).Wake(context.Background(), registry.Chat{ChatID: "c1", Wake: socket}, "hello"); err != nil {
				t.Fatal(err)
			}
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			var closed atomic.Bool
			go func() {
				time.Sleep(100 * time.Millisecond) // the time an early return would have
				closed.Store(true)
				conn.Close()
			}()
			code := Run(row.ctx, row.args, strings.NewReader(""), io.Discard, io.Discard, "1.0.0")
			if early := !closed.Load(); early || code != row.code {
				t.Fatalf("Run = %d, before its connection closed: %v; want %d, after", code, early, row.code)
			}
		})
	}
}

func TestOmpExtensionPrintsAFileThatStands(t *testing.T) {
	code, out, _ := runCLI(t, "", "omp-extension")
	path := strings.TrimSpace(out)
	if body, err := os.ReadFile(path); code != 0 || err != nil || filepath.Base(path) != "omp.js" || len(body) == 0 {
		t.Fatalf("omp-extension = %d, %q, %v; want the path of omp.js", code, out, err)
	}
}
