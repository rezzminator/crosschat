package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

const (
	ompChat     = "01a20000-0000-7000-8000-0000000000c1"
	ompSession1 = "01a20000-0000-7000-8000-000000000001"
)

func TestOMPHomeIsTheAgentDirectoryOfItsEnvironment(t *testing.T) {
	for _, row := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, "/scratch/.omp/agent"},
		{"its own variable", map[string]string{"PI_CODING_AGENT_DIR": "/own"}, "/own"},
		{"another root", map[string]string{"PI_CONFIG_DIR": ".pi"}, "/scratch/.pi/agent"},
		{"a profile wins over the variable, as in omp", map[string]string{"OMP_PROFILE": "work", "PI_CODING_AGENT_DIR": "/own"}, "/scratch/.omp/profiles/work/agent"},
		{"the default profile is none", map[string]string{"PI_PROFILE": "default"}, "/scratch/.omp/agent"},
		{"the older variable, the newer one unset", map[string]string{"PI_PROFILE": "p"}, "/scratch/.omp/profiles/p/agent"},
		{"an empty profile wins over the older variable, as in omp", map[string]string{"OMP_PROFILE": "", "PI_PROFILE": "p", "PI_CODING_AGENT_DIR": "/own"}, "/own"},
	} {
		t.Setenv("HOME", "/scratch")
		for _, k := range []string{"PI_CODING_AGENT_DIR", "PI_CONFIG_DIR", "OMP_PROFILE", "PI_PROFILE"} {
			v, set := row.env[k]
			t.Setenv(k, v) // brings the variable back after the test
			if !set {
				if err := os.Unsetenv(k); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := (OMP{}).Home(); got != row.want {
			t.Errorf("%s: Home = %q; want %q", row.name, got, row.want)
		}
	}
}

func TestOMPCommandLines(t *testing.T) {
	t.Setenv("HOME", "/scratch")
	previous := ompExtension
	t.Cleanup(func() { ompExtension = previous })
	ompExtension = func() (string, error) { return "/x/omp.js", nil }
	pending := registry.Chat{ChatID: ompChat, SessionID: registry.PendingSession(ompChat), Name: "scout", NameSource: "user", Model: "p/m", Effort: "low", Directory: "/work"}
	home := t.TempDir()
	file := filepath.Join(home, "sessions", "-work", "2026-01-02T03-04-05-000Z_"+ompSession1+".jsonl")
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	prompted := registry.Chat{SessionID: ompSession1, PromptCount: 1, Name: "Pier", NameSource: "engine", TranscriptPath: file}
	located, unsaved := prompted, prompted
	located.TranscriptPath, located.Home = "", home
	unsaved.TranscriptPath, unsaved.Home = "/gone/x_"+ompSession1+".jsonl", t.TempDir()
	unprompted := registry.Chat{SessionID: ompSession1}
	fork := registry.Chat{ChatID: ompChat, SessionID: registry.PendingSession(ompChat)}
	spec := launch.Spec{Bin: "/opt/omp", Args: []string{"--add-dir", "/x"}}
	named := map[string]string{"CROSSCHAT_NAME": "scout"}
	none := map[string]string{}
	type built = func() (terminal.Command, error)
	for _, row := range []struct {
		name string
		run  built
		want string
		env  map[string]string
	}{
		{"new screen, a prompt that starts with a dash", func() (terminal.Command, error) { return OMP{}.Interactive(pending, spec, "-hi") },
			"/opt/omp --session-id " + ompChat + " --model p/m --thinking low -e /x/omp.js --add-dir /x -- -hi", named},
		{"screen resumed", func() (terminal.Command, error) { return OMP{}.Interactive(prompted, launch.Spec{}, "") },
			"omp --resume " + ompSession1 + " -e /x/omp.js", none},
		{"screen of a session whose file only its home tells", func() (terminal.Command, error) { return OMP{}.Interactive(located, launch.Spec{}, "") },
			"omp --resume " + ompSession1 + " -e /x/omp.js", none},
		{"screen of a session that ended before its first answer", func() (terminal.Command, error) { return OMP{}.Interactive(unsaved, launch.Spec{}, "") },
			"omp --session-id " + ompSession1 + " -e /x/omp.js", none},
		{"turn of a session that ended before its first answer", func() (terminal.Command, error) { return OMP{}.Turn(unsaved, launch.Spec{}, "hi") },
			"omp -p --mode json --session-id " + ompSession1 + " -e /x/omp.js -- hi", none},
		{"screen of a session never prompted, which omp wrote no file of", func() (terminal.Command, error) { return OMP{}.Interactive(unprompted, launch.Spec{}, "") },
			"omp --session-id " + ompSession1 + " -e /x/omp.js", none},
		{"an old session id is no uuid", func() (terminal.Command, error) {
			return OMP{}.Interactive(registry.Chat{SessionID: "OLD1"}, launch.Spec{}, "")
		}, "omp --resume OLD1 -e /x/omp.js", none},
		{"the first start names its session", func() (terminal.Command, error) {
			return OMP{}.Interactive(fork, launch.Spec{First: []string{"--resume=" + ompSession1}}, "")
		}, "omp -e /x/omp.js --resume=" + ompSession1, none},
		{"the home folder", func() (terminal.Command, error) {
			return OMP{}.Interactive(prompted, launch.Spec{Dir: "/scratch/"}, "")
		}, "omp --resume " + ompSession1 + " -e /x/omp.js --allow-home", none},
		{"the home folder, told already", func() (terminal.Command, error) {
			return OMP{}.Interactive(prompted, launch.Spec{Dir: "/scratch", Args: []string{"--allow-home"}}, "")
		}, "omp --resume " + ompSession1 + " -e /x/omp.js --allow-home", none},
		{"a home of its own takes no profile along", func() (terminal.Command, error) {
			return OMP{}.Interactive(prompted, launch.Spec{Env: map[string]string{"PI_CODING_AGENT_DIR": "/h", "PI_PROFILE": "p"}}, "")
		}, "omp --resume " + ompSession1 + " -e /x/omp.js", map[string]string{"OMP_PROFILE": ""}},
		{"turn", func() (terminal.Command, error) { return OMP{}.Turn(pending, spec, "hi") },
			"/opt/omp -p --mode json --session-id " + ompChat + " --model p/m --thinking low -e /x/omp.js --add-dir /x -- hi", named},
		{"turn resumed", func() (terminal.Command, error) { return OMP{}.Turn(prompted, launch.Spec{}, "hi") },
			"omp -p --mode json --resume " + ompSession1 + " -e /x/omp.js -- hi", none},
		{"fork on a screen", func() (terminal.Command, error) {
			return OMP{}.Fork(prompted, fork, launch.Spec{}, false, "")
		}, "omp --fork " + ompSession1 + " --session-id " + ompChat + " -e /x/omp.js", none},
		{"fork headless", func() (terminal.Command, error) {
			return OMP{}.Fork(prompted, fork, launch.Spec{}, true, "go")
		}, "omp -p --mode json --fork " + ompSession1 + " --session-id " + ompChat + " -e /x/omp.js -- go", none},
	} {
		got, err := row.run()
		if err != nil || strings.Join(got.Argv, " ") != row.want || !reflect.DeepEqual(got.Env, row.env) {
			t.Errorf("%s:\n %q %v, %v\nwant\n %s %v", row.name, got.Argv, got.Env, err, row.want, row.env)
		}
	}
	for _, row := range []struct {
		name string
		run  built
		want string
	}{
		{"fork of a pending chat", func() (terminal.Command, error) { return OMP{}.Fork(pending, fork, spec, false, "") }, "omp cannot fork " + ompChat + ": it has no session yet"},
		{"headless fork without a prompt", func() (terminal.Command, error) { return OMP{}.Fork(prompted, fork, spec, true, "") }, "omp fork: a headless fork needs a prompt"},
		{"turn without text", func() (terminal.Command, error) { return OMP{}.Turn(prompted, spec, "") }, "omp turn: no text"},
	} {
		if _, err := row.run(); err == nil || err.Error() != row.want {
			t.Errorf("%s: error = %v; want %q", row.name, err, row.want)
		}
	}
}

// omp keeps its own context: what would add to it is refused, never dropped.
func TestOMPRefusesWhatWouldChangeItsContext(t *testing.T) {
	own, off := "an omp chat keeps the prompt, skills and tools omp gives it", "omp then loads no extension beside it, and no message could reach the chat"
	for _, row := range []struct {
		args []string
		flag string
		why  string
	}{
		{[]string{"--system-prompt", "x"}, "--system-prompt", own},
		{[]string{"--append-system-prompt=x"}, "--append-system-prompt", own},
		{[]string{"--system-prompt-template", "f"}, "--system-prompt-template", own},
		{[]string{"--no-lsp", "--skill", "d"}, "--skill", own},
		{[]string{"--tools", "read"}, "--tools", own},
		{[]string{"--no-tools"}, "--no-tools", off},
		{[]string{"--trusted-extension", "/f"}, "--trusted-extension", off},
	} {
		for name, spec := range map[string]launch.Spec{"kept": {Args: row.args}, "first start": {First: row.args}} {
			_, err := OMP{}.Interactive(registry.Chat{SessionID: ompSession1}, spec, "")
			if want := "omp cannot start with " + row.flag + ": " + row.why; err == nil || err.Error() != want {
				t.Errorf("%q (%s): %v; want %q", row.args, name, err, want)
			}
		}
	}
	// a value that looks like one, and what follows "--", are no flags
	for _, args := range [][]string{{"--add-dir", "--tools"}, {"--", "--tools"}} {
		if _, err := (OMP{}).Interactive(registry.Chat{SessionID: ompSession1}, launch.Spec{Args: args}, ""); err != nil {
			t.Errorf("%q: %v; want no refusal", args, err)
		}
	}
}

// What the tools tell the model to run must run in its shell.
func TestShellProgramIsOneTheShellFinds(t *testing.T) {
	previous := Self
	t.Cleanup(func() { Self = previous })
	Self = "/opt/cross chat/crosschat"
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if got, want := ShellProgram(), "'/opt/cross chat/crosschat'"; got != want {
		t.Errorf("with none on PATH: %q; want %q", got, want)
	}
	if err := testjail.WriteExecutable(filepath.Join(bin, "crosschat"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ShellProgram(); got != "crosschat" {
		t.Errorf("with one on PATH: %q; want crosschat", got)
	}
}

// The binary's own copy of the extension stands alone: omp reads skills and commands from a folder it is given.
func TestOMPExtensionIsWrittenAloneBesideItsLauncher(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	t.Setenv("CROSSCHAT_STATE", state)
	previous := Self
	t.Cleanup(func() { Self = previous })
	for _, self := range []string{"/opt/a/crosschat", "/opt/b/crosschat"} { // an update
		Self = self
		path, err := ompExtension()
		if err != nil || path != filepath.Join(state, "omp", "omp.js") {
			t.Fatalf("ompExtension = %q, %v", path, err)
		}
		if to, err := os.Readlink(filepath.Join(state, "omp", "libexec", "crosschat")); err != nil || to != self {
			t.Fatalf("the launcher is %q, %v; want %s", to, err, self)
		}
		if err := os.WriteFile(filepath.Join(state, "omp", "log.js"), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ompExtension(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(state, "omp"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"libexec", "log.js", "omp.js", "package.json", "tools.js"}; !slices.Equal(names, want) {
		t.Errorf("the extension's folder holds %q; want %q", names, want)
	}
	for _, name := range []string{"omp.js", "log.js", "tools.js", "package.json"} {
		got, err := os.ReadFile(filepath.Join(state, "omp", name))
		want, werr := os.ReadFile(filepath.Join("..", "..", "plugins", "crosschat", name))
		if err != nil || werr != nil || string(got) != string(want) {
			t.Errorf("%s differs from the plugin's: %v, %v", name, err, werr)
		}
	}
}

// A tool call of an omp chat runs crosschat by the launcher link; the link must go on naming the program.
func TestTheLauncherLinkStandsForItsProgram(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"libexec", "bin"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/opt/crosschat", filepath.Join(dir, d, "crosschat")); err != nil {
			t.Fatal(err)
		}
	}
	stable := filepath.Join(dir, "bin", "crosschat") // survives an update, where its target does not
	for self, want := range map[string]string{filepath.Join(dir, "libexec", "crosschat"): "/opt/crosschat", stable: stable, "/opt/crosschat": "/opt/crosschat"} {
		if got := LinkedBinary(self); got != want {
			t.Errorf("LinkedBinary(%s) = %s; want %s", self, got, want)
		}
	}
}

func TestOMPTurnResultReadsTheJSONLines(t *testing.T) {
	header := `{"type":"session","version":3,"id":"` + ompSession1 + `","cwd":"/work"}` + "\n"
	said := func(stop, text, why string) string {
		return `{"type":"message_end","message":{"role":"assistant","stopReason":"` + stop + `","errorMessage":"` + why + `","content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"` + text + `"}]}}` + "\n"
	}
	for _, row := range []struct{ name, out, answer, turnErr string }{
		{"the last answer counts, a warning is no event", "Working...\n" + header + `{"type":"message_end","message":{"role":"user","content":"go"}}` + "\n" + said("toolUse", "looking", "") +
			`{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"out"}]}}` + "\n" + said("stop", "Painted", "") + `{"type":"agent_end","messages":[]}`, "Painted", ""},
		{"an attempt that was tried again", header + said("error", "", "overloaded") + said("stop", "Painted", ""), "Painted", ""},
		{"an error", header + said("error", "", "overloaded"), "", "overloaded"},
		{"an interrupt", header + said("aborted", "half", ""), "half", "the turn was interrupted before it answered"},
		{"no answer", header, "", "the turn ended with no answer"},
	} {
		sid, answer, turnErr, err := OMP{}.TurnResult([]byte(row.out))
		if sid != ompSession1 || answer != row.answer || turnErr != row.turnErr || err != nil {
			t.Errorf("%s: TurnResult = %q, %q, %q, %v; want %q, %q", row.name, sid, answer, turnErr, err, row.answer, row.turnErr)
		}
	}
	if _, _, _, err := (OMP{}).TurnResult([]byte("Error: no key\n")); err == nil || err.Error() != "omp turn result: no JSON event in the output" {
		t.Errorf("TurnResult of no event = %v; want the no-event error", err)
	}
}

func TestOMPOpsOfAChatOffScreenHaveNoRoute(t *testing.T) {
	ops := map[string]func(context.Context, registry.Chat) error{
		"interrupt": OMP{}.Interrupt,
		"rename":    func(ctx context.Context, c registry.Chat) error { return OMP{}.Rename(ctx, c, "plan") },
		"retune":    func(ctx context.Context, c registry.Chat) error { return OMP{}.Retune(ctx, c, "p/m", "low") },
	}
	for what, c := range map[string]registry.Chat{
		"headless": {ChatID: "c1", SessionID: "s1", State: registry.StateIdle, Hosting: registry.HostingHeadless},
		"ended":    {ChatID: "c2", SessionID: "s2", State: registry.StateEnded, Hosting: registry.HostingPane},
		"pending":  {ChatID: "c3", SessionID: "pending:c3", State: registry.StateIdle, Hosting: registry.HostingPane},
	} {
		for op, run := range ops {
			// an op that reached the extension would wait for its answer past this deadline
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := run(ctx, c)
			cancel()
			if nr := new(ErrNoRoute); !errors.As(err, &nr) || nr.What != op || nr.Engine != "omp" {
				t.Errorf("%s of a %s chat = %v; want no route for %s", op, what, err, op)
			}
		}
	}
	if err := (OMP{}).Retune(context.Background(), registry.Chat{}, "", "loud"); err == nil || !strings.HasPrefix(err.Error(), `omp retune: "loud" is no thinking level`) {
		t.Errorf("Retune to no level = %v", err)
	}
}

func TestOMPAdoptNamesTheSessionItsTerminalShows(t *testing.T) {
	home := t.TempDir()
	agent := filepath.Join(home, ".omp", "agent")
	profile := filepath.Join(home, ".omp", "profiles", "work", "agent")
	file := func(root, id string) string {
		return filepath.Join(root, "sessions", "-work-pier", "2026-01-02T03-04-05-000Z_"+id+".jsonl")
	}
	write := func(path, body string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	const other = "01a20000-0000-7000-8000-000000000009"
	write(file(agent, ompSession1), `{"type":"title","v":1,"title":"Pier","source":"user","updatedAt":"x","pad":""}`+"\n"+`{"type":"session","version":3,"id":"`+ompSession1+`","cwd":"/work/pier"}`+"\n")
	note := func(root, tty, session string) {
		write(filepath.Join(root, "terminal-sessions", tty), "/work/pier\n"+file(root, session)+"\nfresh\n")
	}
	note(agent, "pts-3", ompSession1)
	note(agent, "ttys004", other) // its file comes with the first answer
	note(profile, "pts-3", other)
	write(filepath.Join(agent, "terminal-sessions", "ttys005"), "/work/pier\n")
	tty := ""
	previous := terminalOf
	t.Cleanup(func() { terminalOf = previous })
	terminalOf = func(pid int) (string, error) {
		if pid == os.Getpid() {
			return tty, nil
		}
		return "", nil
	}
	for _, row := range []struct {
		name, tty string
		args      []string
		session   string
		title     string
		own       []string
		err       error
	}{
		{"a named one", "pts/3", []string{"omp", "--model", "p/m", "--thinking=low", "--no-lsp", "paint it"}, ompSession1, "Pier", []string{"--no-lsp"}, nil},
		{"a script of bun, started by its launch word", "pts/3", []string{"bun", "/opt/bin/omp", "launch", "--model", "p/m", "--thinking", "low"}, ompSession1, "Pier", nil, nil},
		{"one with no answer yet", "ttys004", []string{"omp", "--model", "p/m", "--thinking", "low"}, other, "", nil, nil},
		{"one of a profile", "pts/3", []string{"omp", "--profile", "work", "--model", "p/m", "--thinking", "low"}, other, "", []string{"--profile", "work"}, nil},
		{"no note of its terminal", "pts/9", []string{"omp"}, "", "", nil, ErrNoSession},
		{"a note with no session", "ttys005", []string{"omp"}, "", "", nil, ErrNoSession},
		{"no terminal", "", []string{"omp"}, "", "", nil, ErrNoSession},
		{"a turn", "pts/3", []string{"omp", "-p", "hi"}, "", "", nil, ErrNotAChat},
		{"one that saves nothing", "pts/3", []string{"omp", "--no-session"}, "", "", nil, ErrNotAChat},
		{"a server", "pts/3", []string{"omp", "--mode", "rpc"}, "", "", nil, ErrNotAChat},
		{"a subcommand", "pts/3", []string{"omp", "models"}, "", "", nil, ErrNotAChat},
	} {
		tty = row.tty
		p := here(t, home, "/work/pier", row.args...)
		p.Env["PI_SESSION_ID"], p.Env["OMP_X"] = "parent", "1"
		p.Start = longAgo(t, p.Start)
		got, err := OMP{}.Adopt(p)
		if !errors.Is(err, row.err) || (err != nil) != (row.err != nil) || got.Event.SessionID != row.session || got.Event.Name != row.title {
			t.Errorf("%s: %+v, %v; want session %q named %q, %v", row.name, got.Event, err, row.session, row.title, row.err)
			continue
		}
		if row.err != nil {
			continue
		}
		if got.Event.Model != "p/m" || got.Event.Effort != "low" || got.Event.Directory != "/work/pier" || !slices.Equal(got.Launch.Args, row.own) || !reflect.DeepEqual(got.Launch.Env, map[string]string{"OMP_X": "1"}) {
			t.Errorf("%s: %+v started with %q %v; want p/m, low, /work/pier, %q, OMP_X", row.name, got.Event, got.Launch.Args, got.Launch.Env, row.own)
		}
	}
	// until omp has started, the note may be of the omp before it
	tty = "pts/3"
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(agent, "terminal-sessions", "pts-3"), old, old); err != nil {
		t.Fatal(err)
	}
	p := here(t, home, "/work/pier", "omp", "--resume", ompSession1)
	p.Start = startedNow(t, p.Start)
	if got, err := (OMP{}).Adopt(p); !errors.Is(err, ErrNoSession) {
		t.Errorf("a starting omp under an old note = %+v, %v; want ErrNoSession", got.Event, err)
	}
	// Once it is up, the note is its own only when it was told to open that session.
	for _, row := range []struct {
		args []string
		want bool
	}{
		{[]string{"--resume", ompSession1}, true},
		{[]string{"--resume=" + file(agent, ompSession1)}, true},
		{[]string{"-r", strings.ToUpper(ompSession1[:12])}, true},
		{[]string{"--session", "2026-01-02T03-04-05-000Z_" + ompSession1}, true},
		{[]string{"--restore", ompSession1}, true},
		{[]string{"--session-id", ompSession1}, true},
		{nil, false},
		{[]string{"--resume"}, false}, // its picker is open
		{[]string{"--continue"}, false},
		{[]string{"--resume", other}, false},
		{[]string{ompSession1}, false}, // a prompt
	} {
		p := here(t, home, "/work/pier", append([]string{"omp"}, row.args...)...)
		p.Start = longAgo(t, p.Start)
		got, err := OMP{}.Adopt(p)
		if row.want && (err != nil || got.Event.SessionID != ompSession1) || !row.want && !errors.Is(err, ErrNoSession) {
			t.Errorf("omp %q under an old note = %+v, %v; want the noted session %v, else ErrNoSession", row.args, got.Event, err, row.want)
		}
	}
}

func TestOMPCandidateIsNoWorkerOfIts(t *testing.T) {
	for args, want := range map[string]bool{
		"omp": true, "/opt/bin/omp --resume x": true, "bun /opt/bin/omp": true, "/opt/bin/omp __omp_worker_daemon": false,
		"vim omp.md": false, "sh -c omp": false, "": false, "/opt/bin/bun /opt/bin/omp --resume x": true, "bun /opt/bin/omp __omp_worker_daemon": false,
		"vim omp": false, "ssh omp": false, "less /w/omp": false, "bun run omp": false, "bun": false,
	} {
		if got := (OMP{}).Candidate(strings.Fields(args)); got != want {
			t.Errorf("Candidate(%q) = %v; want %v", args, got, want)
		}
	}
}

func TestOMPCallerIsTheSessionGivenElseTheOneOfTheHost(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := proc.Process{PID: 777, Start: "t0"}
	for _, s := range []string{"s-a", "s-b"} { // the second takes the screen
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "omp", SessionID: s, Source: "startup", HostPID: host.PID, HostStart: host.Start}); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		name, session, want, err string
	}{
		{"given", "s-a", "s-a", ""},
		{"of the host", "", "s-b", ""},
		{"unknown", "s-z", "", "omp caller: no chat recorded for session s-z"},
	} {
		c, err := OMP{}.Caller(ctx, reg, host, map[string]any{"session_id": row.session}, nil)
		if row.err != "" && (err == nil || err.Error() != row.err) || row.err == "" && (err != nil || c.SessionID != row.want) {
			t.Errorf("%s: Caller = %+v, %v; want %q, %q", row.name, c, err, row.want, row.err)
		}
	}
	if _, err := (OMP{}).Caller(ctx, reg, proc.Process{PID: 1, Start: "x"}, nil, nil); err == nil {
		t.Error("Caller of a host with no chat = nil error")
	}
}

// What marks a command of an omp tool shell stays out of what crosschat starts; a person's own value stays.
func TestLeaveOMPShellDropsOnlyWhatOMPSet(t *testing.T) {
	set := func(env map[string]string) {
		for k, v := range env {
			t.Setenv(k, v)
		}
	}
	names := []string{"OMP_BASH_SESSION", "CI", "PAGER", "EDITOR", "PI_SESSION_ID"}
	held := func() string {
		var out []string
		for _, k := range names {
			if v, ok := os.LookupEnv(k); ok {
				out = append(out, k+"="+v)
			}
		}
		return strings.Join(out, " ")
	}
	set(map[string]string{"OMPCODE": "", "OMP_BASH_SESSION": "s@1", "CI": "true", "PAGER": "cat", "EDITOR": "vi", "PI_SESSION_ID": "s"})
	if err := LeaveOMPShell(); err != nil || held() != "OMP_BASH_SESSION=s@1 CI=true PAGER=cat EDITOR=vi PI_SESSION_ID=s" {
		t.Errorf("outside omp: %q, %v; want nothing dropped", held(), err)
	}
	t.Setenv("OMPCODE", "1")
	if err := LeaveOMPShell(); err != nil || held() != "EDITOR=vi PI_SESSION_ID=s" {
		t.Errorf("in an omp shell: %q, %v; want EDITOR and PI_SESSION_ID kept", held(), err)
	}
}

// longAgo and startedNow are the start time of this process moved, in the form its system records.
func longAgo(t *testing.T, start string) string {
	return startMoved(t, start, time.Now().Add(-10*time.Minute))
}
func startedNow(t *testing.T, start string) string { return startMoved(t, start, time.Now()) }

func startMoved(t *testing.T, start string, to time.Time) string {
	t.Helper()
	at, err := proc.StartedAt(start)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(start, ".") { // macOS: seconds.microseconds
		return fmt.Sprintf("%d.%06d", to.Unix(), to.Nanosecond()/1000)
	}
	var ticks int64 // Linux: hundredths of a second since boot
	if err := json.Unmarshal([]byte(start), &ticks); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(max(0, ticks+to.Sub(at).Milliseconds()/10))
}
