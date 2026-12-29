package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestReadArgsNeverKeepsAPrompt(t *testing.T) {
	for _, row := range []struct {
		name  string
		flags map[string]arity
		args  []string
		own   []string
		words []string
		taken map[string]string
	}{
		{"claude prompt last", claudeFlags, []string{"--verbose", "fix it"}, []string{"--verbose"}, []string{"fix it"}, nil},
		{"claude session, name and model go", claudeFlags, []string{"--resume", "s1", "-n", "pier", "--model=m1", "--effort", "high", "--permission-mode", "plan"}, []string{"--permission-mode", "plan"}, nil, map[string]string{"--resume": "s1", "-n": "pier", "--model": "m1", "--effort": "high"}},
		{"claude resume with no id", claudeFlags, []string{"--resume", "--chrome"}, []string{"--chrome"}, nil, map[string]string{"--resume": ""}},
		{"claude variadic keeps its words", claudeFlags, []string{"--add-dir", "/a", "/b", "--ide", "go"}, []string{"--add-dir", "/a", "/b", "--ide"}, []string{"go"}, nil},
		{"claude value starting with a dash", claudeFlags, []string{"--append-system-prompt", "- be brief", "go"}, []string{"--append-system-prompt", "- be brief"}, []string{"go"}, nil},
		{"an unknown flag before a word goes with it", claudeFlags, []string{"--brand-new", "send this", "--ide"}, []string{"--ide"}, []string{"send this"}, nil},
		{"an unknown flag alone or inline stays", claudeFlags, []string{"--brand-new", "--other=x"}, []string{"--brand-new", "--other=x"}, nil, nil},
		{"after -- all is prompt", claudeFlags, []string{"--ide", "--", "--verbose"}, []string{"--ide"}, []string{"--verbose"}, nil},
		{"codex", codexFlags, []string{"-c", "k=v", "-mg-1", "resume", "--last", "-s", "read-only", "go"}, []string{"-c", "k=v", "-s", "read-only"}, []string{"resume", "go"}, map[string]string{"-m": "g-1", "--last": ""}},
		{"opencode", openCodeFlags, []string{"-m", "p/m", "--prompt", "go", "--port", "9", "sub"}, []string{"--port", "9"}, []string{"sub"}, map[string]string{"-m": "p/m", "--prompt": "go"}},
		{"none", claudeFlags, nil, nil, nil, nil},
	} {
		if row.taken == nil {
			row.taken = map[string]string{}
		}
		got := readArgs(row.args, row.flags)
		if want := (commandLine{row.own, row.taken, row.words}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: readArgs(%q) = %+v; want %+v", row.name, row.args, got, want)
		}
	}
}

// here is this test's own process started with args, env under home.
func here(t *testing.T, home, dir string, args ...string) Running {
	t.Helper()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return Running{proc.Process{PID: os.Getpid(), Start: start, Args: args}, map[string]string{"HOME": home, "PATH": "/bin"}, dir}
}

func TestClaudeAdoptReadsTheSessionsFile(t *testing.T) {
	now := time.Now().UnixMilli()
	file := func(more string) string {
		return fmt.Sprintf(`{"sessionId":"s1","cwd":"/work/pier","startedAt":%d,"name":"pier","nameSource":"user","messagingSocketPath":"/tmp/x.sock"%s}`, now, more)
	}
	want := registry.Event{Engine: "claude", SessionID: "s1", Directory: "/work/pier", Wake: "/tmp/x.sock", Name: "pier", NameSource: "user", Model: "m1", BornAt: now}
	waiting := want
	waiting.State, waiting.WaitingFor = "waiting", "permission"
	for _, row := range []struct {
		name, body string
		want       registry.Event
		err        error
	}{
		{"interactive", file(`,"kind":"interactive","status":"weird"`), want, nil},
		{"waiting", file(`,"status":"waiting","waitingFor":"permission"`), waiting, nil},
		{"another kind", file(`,"kind":"print"`), registry.Event{}, ErrNotAChat},
		{"no file", "", registry.Event{}, ErrNotAChat},
		{"no session yet", `{"kind":"interactive"}`, registry.Event{}, ErrNoSession},
		{"a dead process's file under a reused pid", `{"sessionId":"s1","startedAt":1000}`, registry.Event{}, ErrNotAChat},
	} {
		home := t.TempDir()
		if row.body != "" {
			writeSession(t, filepath.Join(home, ".claude"), os.Getpid(), row.body)
		}
		p := here(t, home, "/work/started", "claude", "--model", "m1", "--ide", "go")
		p.Env["ANTHROPIC_BASE_URL"], p.Env["CLAUDE_CODE_SESSION_ID"], p.Env["FORCE_PROMPT_CACHING_5M"] = "u", "s1", "1"
		got, err := Claude{}.Adopt(p)
		if !errors.Is(err, row.err) || (err != nil) != (row.err != nil) {
			t.Errorf("%s: error %v; want %v", row.name, err, row.err)
			continue
		}
		if row.err != nil {
			continue
		}
		row.want.Home = filepath.Join(home, ".claude")
		if !reflect.DeepEqual(got.Event, row.want) {
			t.Errorf("%s: event %+v; want %+v", row.name, got.Event, row.want)
		}
		if want := (launch.Spec{Args: []string{"--ide"}, Dir: "/work/started", Env: map[string]string{"ANTHROPIC_BASE_URL": "u", "FORCE_PROMPT_CACHING_5M": "1"}}); !reflect.DeepEqual(got.Launch, want) {
			t.Errorf("%s: launch %+v; want %+v", row.name, got.Launch, want)
		}
	}
	home := t.TempDir()
	writeSession(t, filepath.Join(home, ".claude"), os.Getpid(), `{"sessionId":`)
	if _, err := (Claude{}).Adopt(here(t, home, "", "claude")); err == nil || errors.Is(err, ErrNotAChat) {
		t.Errorf("a malformed sessions file = %v; want its own error", err)
	}
}

func TestCodexAdoptNamesTheThread(t *testing.T) {
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	const foreign = "01a10000-0000-7000-8000-000000000001"
	for _, row := range []struct {
		name string
		args []string
		held string // the first line of a rollout this process holds open to write
		read string // the first line of a newer one it holds open to read only
		want string
		err  error
	}{
		{"resumed", []string{"codex", "-m", "g-1", "-c", `model_reasoning_effort="low"`, "-c", "k=v", "resume", thread, "go"}, "", "", thread, nil},
		{"a rollout it holds wins over the command line", []string{"codex", "-m", "g-1", "-c", "model_reasoning_effort=low", "-c", "k=v", "resume", "00000000-0000-0000-0000-000000000000"}, `{"type":"session_meta","payload":{"id":"` + thread + `","source":"cli"}}`, "", thread, nil},
		{"a sub-agent's rollout names nothing", []string{"codex"}, `{"type":"session_meta","payload":{"id":"x","source":{"subagent":{}}}}`, "", "", ErrNoSession},
		{"no thread yet", []string{"codex", "draw a pier"}, "", "", "", ErrNoSession},
		{"resume of the last one", []string{"codex", "resume", "--last"}, "", "", "", ErrNoSession},
		{"exec", []string{"codex", "-c", "k=v", "exec", "resume", thread}, "", "", "", ErrNotAChat},
		{"the app server", []string{"codex", "-c", "k=v", "app-server", "--listen", "unix://"}, "", "", "", ErrNotAChat},
		{"a rollout it only reads names nothing", []string{"codex"}, "", `{"type":"session_meta","payload":{"id":"` + foreign + `","source":"cli"}}`, "", ErrNoSession},
		{"its own beside a newer one it only reads", []string{"codex", "-m", "g-1", "-c", "model_reasoning_effort=low", "-c", "k=v"}, `{"type":"session_meta","payload":{"id":"` + thread + `","source":"cli"}}`, `{"type":"session_meta","payload":{"id":"` + foreign + `","source":"cli"}}`, thread, nil},
	} {
		home := t.TempDir()
		if row.read != "" {
			if runtime.GOOS != "linux" {
				continue
			}
			path := filepath.Join(home, "rollout-2026-01-02T03-04-05-"+foreign+".jsonl")
			if err := os.WriteFile(path, []byte(row.read+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
			old, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close() // the rows that open one come last
		}
		var f *os.File
		if row.held != "" {
			if runtime.GOOS != "linux" {
				continue // no other system tells which files a process holds
			}
			var err error
			f, err = os.Create(filepath.Join(home, "rollout-2026-01-02T03-04-05-"+thread+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(row.held + "\n"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := Codex{}.Adopt(here(t, home, "/work/pier", row.args...))
		f.Close() // nil when the row holds none: an error, no matter
		if !errors.Is(err, row.err) || (err != nil) != (row.err != nil) || got.Event.SessionID != row.want {
			t.Errorf("%s: session %q, %v; want %q, %v", row.name, got.Event.SessionID, err, row.want, row.err)
			continue
		}
		if row.want != "" && (got.Event.Model != "g-1" || got.Event.Effort != "low" || !reflect.DeepEqual(got.Launch.Args, []string{"-c", "k=v"})) {
			t.Errorf("%s: model %q effort %q args %q; want g-1, low, -c k=v", row.name, got.Event.Model, got.Event.Effort, got.Launch.Args)
		}
	}
}

func TestOpenCodeAdoptNamesTheSessionOfItsFolder(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(data, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{`CREATE TABLE session (id TEXT, parent_id TEXT, directory TEXT, title TEXT, time_updated INTEGER)`, `CREATE TABLE message (id TEXT)`, `CREATE TABLE part (id TEXT)`,
		fmt.Sprintf(`INSERT INTO session VALUES ('ses_pier',NULL,'/work/pier','Paint',%d),('ses_old',NULL,'/work/dock','New session - x',1)`, time.Now().UnixMilli())} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		name                   string
		args                   []string
		want, title, nameOrder string
		err                    error
	}{
		{"its folder's", []string{"opencode", "--port", "9"}, "ses_pier", "Paint", "engine", nil},
		{"a project argument", []string{"opencode", "../pier"}, "ses_pier", "Paint", "engine", nil},
		{"the one named", []string{"opencode", "-s", "ses_old"}, "ses_old", "New session - x", "auto", nil},
		{"none since it started", []string{"opencode", "/work/dock"}, "", "", "", ErrNoSession},
		{"a server", []string{"opencode", "serve"}, "", "", "", ErrNotAChat},
	} {
		got, err := OpenCode{}.Adopt(here(t, home, "/work/pier", row.args...))
		if !errors.Is(err, row.err) || (err != nil) != (row.err != nil) || got.Event.SessionID != row.want || got.Event.Name != row.title || got.Event.NameSource != row.nameOrder {
			t.Errorf("%s: %+v, %v; want session %q named %q (%s), %v", row.name, got.Event, err, row.want, row.title, row.nameOrder, row.err)
		}
	}
}

// idleScreen is a live process of this user that shows name as its program.
func idleScreen(t *testing.T, name, dir string, env ...string) {
	t.Helper()
	screenHolding(t, name, dir, nil, env...)
}

// screenHolding is idleScreen with files open in it.
func screenHolding(t *testing.T, name, dir string, files []*os.File, env ...string) {
	t.Helper()
	cmd := &exec.Cmd{Path: testjail.Unrestricted(t, "/bin/cat"), Args: []string{name}, Dir: dir, Env: env, ExtraFiles: files}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, f := range files { // the screen alone holds them
		f.Close()
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		all, err := proc.List()
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(all, func(o proc.Process) bool { return o.PID == cmd.Process.Pid && slices.Equal(o.Args, []string{name}) }) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d never showed its arguments", cmd.Process.Pid)
		}
	}
}

// A store names no process: a second screen of the folder makes its newest session anyone's.
func TestAdoptGuessesNoSessionBesideAnotherScreenOfTheFolder(t *testing.T) {
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	home := t.TempDir()
	// Resolved, as the kernel names a process's folder.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for file, stmts := range map[string][]string{
		filepath.Join(home, ".codex", "state_5.sqlite"): {`CREATE TABLE threads (id TEXT, rollout_path TEXT, created_at INTEGER, updated_at INTEGER, source TEXT, cwd TEXT)`,
			fmt.Sprintf(`INSERT INTO threads VALUES ('%s','',%d,%d,'cli','%s')`, thread, now, now, dir)},
		filepath.Join(data, "opencode.db"): {`CREATE TABLE session (id TEXT, parent_id TEXT, directory TEXT, title TEXT, time_updated INTEGER)`, `CREATE TABLE message (id TEXT)`, `CREATE TABLE part (id TEXT)`,
			fmt.Sprintf(`INSERT INTO session VALUES ('ses_pier',NULL,'%s','Paint',%d)`, dir, now*1000)},
	} {
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		db.Close()
	}
	// rollout is an open rollout of another thread.
	rollout := func(flag int) []*os.File {
		path := filepath.Join(t.TempDir(), "rollout-2026-01-02T03-04-05-01a10000-0000-7000-8000-000000000001.jsonl")
		if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"other","source":"cli"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, flag, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return []*os.File{f}
	}
	// Under --no-daemon the threads are the process's own, and Linux tells which it writes: none means none.
	// Elsewhere a screen beside it could hold the thread: what it writes is not told.
	ownDaemon, ownErr := thread, error(nil)
	besideWriter, besideWriterErr := "", ErrNoSession
	if runtime.GOOS == "linux" {
		ownDaemon, ownErr = "", ErrNoSession
		besideWriter, besideWriterErr = thread, nil
	}
	for _, row := range []struct {
		name  string
		eng   Adopter
		other func()
		want  string
		err   error
		args  []string
	}{
		{"codex alone", Codex{}, func() {}, thread, nil, nil},
		{"codex alone that told of no thread it writes", Codex{}, func() {}, ownDaemon, ownErr, []string{"--no-daemon"}},
		{"codex beside one of another folder", Codex{}, func() { idleScreen(t, "codex", t.TempDir(), "HOME="+home) }, thread, nil, nil},
		{"codex beside one of another home", Codex{}, func() { idleScreen(t, "codex", dir, "HOME="+t.TempDir()) }, thread, nil, nil},
		{"codex beside one of its folder writing its own rollout", Codex{}, func() { screenHolding(t, "codex", dir, rollout(os.O_RDWR|os.O_APPEND), "HOME="+home) }, besideWriter, besideWriterErr, nil},
		{"codex beside one of its folder only reading a rollout", Codex{}, func() { screenHolding(t, "codex", dir, rollout(os.O_RDONLY), "HOME="+home) }, "", ErrNoSession, nil},
		{"codex beside another of its folder", Codex{}, func() { idleScreen(t, "codex", dir, "HOME="+home) }, "", ErrNoSession, nil},
		{"opencode alone", OpenCode{}, func() {}, "ses_pier", nil, nil},
		{"opencode beside another of its folder", OpenCode{}, func() { idleScreen(t, "opencode", dir, "HOME="+home) }, "", ErrNoSession, nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			row.other()
			name := "opencode"
			if _, ok := row.eng.(Codex); ok {
				name = "codex"
			}
			got, err := row.eng.Adopt(here(t, home, dir, append([]string{name}, row.args...)...))
			if !errors.Is(err, row.err) || (err != nil) != (row.err != nil) || got.Event.SessionID != row.want {
				t.Fatalf("Adopt = %q, %v; want %q, %v", got.Event.SessionID, err, row.want, row.err)
			}
		})
	}
}

// -C names the folder a restart starts in, and an inline config flag counts.
func TestCodexAdoptKeepsTheFolderAndEffortOfItsFlags(t *testing.T) {
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	for _, row := range []struct {
		args        []string
		dir, effort string
		own         []string
	}{
		{[]string{"codex", "-C", "/work/dock", "resume", thread}, "/work/dock", "", nil},
		{[]string{"codex", "--cd=../dock", "resume", thread}, "/work/dock", "", nil},
		{[]string{"codex", "-C", "/work/dock/", "resume", thread}, "/work/dock", "", nil},
		{[]string{"codex", "--config=model_reasoning_effort=high", "resume", thread}, "/work/pier", "high", nil},
		{[]string{"codex", `-cmodel_reasoning_effort="low"`, "--config=k=v", "resume", thread}, "/work/pier", "low", []string{"--config=k=v"}},
	} {
		got, err := Codex{}.Adopt(here(t, t.TempDir(), "/work/pier", row.args...))
		if err != nil || got.Launch.Dir != row.dir || got.Event.Effort != row.effort || !slices.Equal(got.Launch.Args, row.own) {
			t.Errorf("%q: folder %q effort %q args %q, %v; want %q, %q, %q", row.args, got.Launch.Dir, got.Event.Effort, got.Launch.Args, err, row.dir, row.effort, row.own)
		}
	}
}
