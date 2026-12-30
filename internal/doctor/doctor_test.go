package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// fakeCodex puts a codex on an otherwise empty PATH whose `queue --help`
// exits with code.
func fakeCodex(t *testing.T, code int) string {
	t.Helper()
	dir := fakeTmux(t)
	path := filepath.Join(dir, "codex")
	body := "#!/bin/sh\necho 'unknown subcommand queue'\nexit " + strconv.Itoa(code) + "\n"
	if err := testjail.WriteExecutable(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return path
}

// fakeTmux is a PATH holding only a tmux; its folder is returned.
func fakeTmux(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := testjail.WriteExecutable(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return dir
}

// claudeState makes home one Claude keeps state in.
func claudeState(t *testing.T, home string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
}

var logSince = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// logRows is the log checks' rows while nothing was ever logged.
func logRows() string {
	dir, err := paths.LogDir()
	if err != nil {
		return err.Error()
	}
	return "ok log-dir: " + dir + " no rows yet\nok errors: none since 2026-01-01T00:00:00Z\nok warnings: 0 warning rows since 2026-01-01T00:00:00Z\n" +
		"ok lock: the log takes no lock\nok log-size: every level file under 80% of 20 MiB\n"
}

// noSettings is the settings row where no file is.
func noSettings() string { return "ok settings: no engine named in " + settingsFile() + "\n" }

func settingsFile() string {
	return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "crosschat", "settings.json")
}

const newRows = "ok unclaimed-ops: none older than 10 s\n" +
	"ok busy-headless-chats: every busy headless chat has a live runner\n" +
	"ok overdue-schedules: none over 60 s late\n" +
	"ok terminal: tmux is available\n"

func TestSettingsRowSaysWhatCannotWork(t *testing.T) {
	bin := filepath.Join(fakeTmux(t), "tmux")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, home := settingsFile(), t.TempDir()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, want string }{
		{`{"engines":{"claude":{"bin":"` + bin + `","homes":{"a":"` + home + `"},"default":"a"},"codex":{"bin":"tmux"}}}`, "ok settings: " + path + ": claude homes a, default a, started by " + bin + "; codex, started by tmux"},
		{`{"engines":`, "FAIL settings: settings file " + path + ": unexpected EOF — fix: correct the file, or remove it; until then new chats start as if there were none"},
		{`{"engines":{"opencode":{"bin":"gone","homes":{"a":"/no/such"}}}}`, "WARN settings: " + path + `: opencode bin: exec: "gone": executable file not found in $PATH; opencode takes no home; opencode home a: stat /no/such: no such file or directory — fix: correct the file`},
	} {
		if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := settingsRow().String(); got != tc.want {
			t.Errorf("settings row = %q; want %q", got, tc.want)
		}
	}
}

func TestPluginRowSaysWhichEngineLacksCrosschat(t *testing.T) {
	ctx := context.Background()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := map[string]string{"claude": t.TempDir(), "codex": t.TempDir()}
	t.Setenv("CLAUDE_CONFIG_DIR", home["claude"])
	t.Setenv("CODEX_HOME", home["codex"])
	home["opencode"] = engine.Home("opencode")
	home["omp"] = t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", home["omp"])
	other := t.TempDir()
	second, bare := t.TempDir(), t.TempDir() // two Claude homes, bare with no state
	bare2 := t.TempDir()
	claudeState(t, home["claude"])
	claudeState(t, second)
	const fix = " — fix: install it there: https://github.com/rezzminator/crosschat#install"
	lacks := func(name string) string {
		return "WARN plugin." + name + ": " + name + " does not have the crosschat plugin on, so its chats take no messages: "
	}
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	self := proc.Process{PID: os.Getpid(), Start: start}
	if err := reg.Load(ctx, "codex", self, self); err != nil {
		t.Fatal(err)
	}
	joined := []registry.Chat{{Engine: "codex", Home: home["codex"], HostPID: self.PID, HostStart: start}, {Engine: "codex", Home: other, HostPID: self.PID, HostStart: start}, {Engine: "codex", Home: home["codex"]}, {Engine: "claude", Home: "/theirs"}}
	refuses := `[ -d "$CODEX_HOME" ] && echo '[]' || { echo no home >&2; exit 1; }`
	for _, row := range []struct {
		name, engine string
		says         string // the engine's command
		settings     string
		running      []registry.Chat
		want         string
	}{
		{"on", "claude", `[ "$*" = "plugin list --json" ] && echo '[{"id":"x@y","enabled":true},{"id":"crosschat@shelf","version":"1.2.3","enabled":true}]'`, "", nil, "ok plugin.claude: " + home["claude"] + ": crosschat@shelf 1.2.3"},
		{"off", "claude", `echo '[{"id":"crosschat@shelf","version":"1.2.3","enabled":false}]'`, "", nil, lacks("claude") + home["claude"] + fix},
		{"another's", "claude", `echo '[{"id":"notcrosschat@shelf","version":"1","enabled":true}]'`, "", nil, lacks("claude") + home["claude"] + fix},
		{"in one home of two", "claude", `case $CLAUDE_CONFIG_DIR in ` + second + `) echo '[]';; *) echo '[{"id":"crosschat@shelf","version":"1","enabled":true}]';; esac`, `{"engines":{"claude":{"homes":{"w":"` + second + `"}}}}`, nil, lacks("claude") + second + fix},
		{"a home without state", "claude", `echo '[{"id":"crosschat@shelf","version":"1","enabled":true}]'`, `{"engines":{"claude":{"homes":{"w":"` + bare + `"}}}}`, nil, "ok plugin.claude: " + home["claude"] + ": crosschat@shelf 1"},
		{"no home with state", "claude", `echo '[]'`, "bare", nil, "ok plugin.claude: not checked: claude has not been opened yet in " + bare + "; " + bare2},
		{"lacking beside a home without state", "claude", `echo '[]'`, `{"engines":{"claude":{"homes":{"w":"` + bare + `"}}}}`, nil, lacks("claude") + home["claude"] + "; " + bare + " (not set up yet)" + fix},
		{"not answering beside a home without state", "claude", `exit 1`, `{"engines":{"claude":{"homes":{"w":"` + bare + `"}}}}`, nil, "WARN plugin.claude: could not ask claude for its plugins: " + home["claude"] + ": claude plugin list --json: exit status 1 "},
		{"on", "codex", `[ "$*" = "mcp list --json" ] && echo '[{"name":"x"},{"name":"crosschat","enabled":true,"transport":{"command":"./x"}}]'`, "", nil, "ok plugin.codex: " + home["codex"] + ": MCP server ./x"},
		{"off", "codex", `echo '[{"name":"crosschat","enabled":false}]'`, "", nil, lacks("codex") + home["codex"] + fix},
		{"loaded by hand", "codex", `echo '[]'`, "", joined, "ok plugin.codex: " + home["codex"] + ": not in its list, loaded another way by 1 running chats; " + other + ": not in its list, loaded another way by 1 running chats"},
		{"off in the home of a running chat", "codex", `[ "$CODEX_HOME" = ` + other + ` ] && echo '[]' || echo '[{"name":"crosschat","enabled":true}]'`, "", []registry.Chat{{Engine: "codex", Home: other}}, lacks("codex") + other + fix},
		{"a home not made yet", "codex", refuses, `{"engines":{"codex":{"homes":{"w":"/w"}}}}`, joined[:1], "ok plugin.codex: " + home["codex"] + ": not in its list, loaded another way by 1 running chats"},
		{"no home made yet", "codex", refuses, "gone", nil, lacks("codex") + "/gone (not set up yet)" + fix},
		{"by a path and by one with options", "opencode", `[ "$*" = "debug config" ] && echo '{"plugin":[["other",{}],["file:///c/crosschat",{"a":1}]]}'`, "", nil, "ok plugin.opencode: " + home["opencode"] + ": file:///c/crosschat"},
		{"no plugin key", "opencode", `echo '{}'`, "", nil, lacks("opencode") + home["opencode"] + fix},
		{"by its file", "omp", `[ "$*" = "config get extensions --json" ] && [ "$PI_CODING_AGENT_DIR" = ` + home["omp"] + ` ] && echo '{"key":"extensions","value":["/c/other.js","/c/crosschat/omp.js"]}'`, "", nil, "ok plugin.omp: " + home["omp"] + ": /c/crosschat/omp.js"},
		{"in none of its homes", "omp", `echo '{"key":"extensions","value":[]}'`, "", nil, "ok plugin.omp: crosschat loads itself into each omp chat it starts; one opened another way takes messages after crosschat join"},
		{"no answer to read", "opencode", `echo sorry`, "", nil, "WARN plugin.opencode: could not ask opencode for its plugins: " + home["opencode"] + ": opencode debug config: invalid character 's' looking for beginning of value"},
	} {
		dir := t.TempDir()
		t.Setenv("PATH", dir)
		if err := testjail.WriteExecutable(filepath.Join(dir, row.engine), []byte("#!/bin/sh\n"+row.says+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		os.Remove(settingsFile())
		if row.settings == "gone" {
			t.Setenv("CODEX_HOME", "/gone")
		}
		if row.settings == "bare" {
			t.Setenv("CLAUDE_CONFIG_DIR", bare)
			row.settings = `{"engines":{"claude":{"homes":{"w":"` + bare2 + `"}}}}`
		}
		if row.settings != "" && row.settings != "gone" {
			if err := os.MkdirAll(filepath.Dir(settingsFile()), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsFile(), []byte(row.settings), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := plugin(ctx, reg, row.engine, row.running).String(); got != row.want {
			t.Errorf("%s, %s: %q\nwant %q", row.engine, row.name, got, row.want)
		}
		t.Setenv("CODEX_HOME", home["codex"])
		t.Setenv("CLAUDE_CONFIG_DIR", home["claude"])
	}
	// An engine whose chats run is asked about even when this process's PATH lacks it.
	t.Setenv("PATH", t.TempDir())
	os.Remove(settingsFile())
	want := "WARN plugin.claude: could not ask claude for its plugins: " + home["claude"] + `: claude plugin list --json: exec: "claude": executable file not found in $PATH `
	if got := plugin(ctx, reg, "claude", []registry.Chat{{Engine: "claude"}}).String(); got != want {
		t.Errorf("claude, running and not on PATH: %q\nwant %q", got, want)
	}
}

func TestRunReportsEachCheck(t *testing.T) {
	testjail.HostTable(t)
	ctx := context.Background()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("healthy and empty", func(t *testing.T) {
		fakeTmux(t)
		db := filepath.Join(t.TempDir(), "crosschat.db")
		var out bytes.Buffer
		code := Run(ctx, &out, io.Discard, false, "1.2.3", db, logSince)
		want := "ok binary: crosschat 1.2.3 at " + binary + "\n" +
			"ok database: " + db + ", schema 6\n" + noSettings() +
			"ok last-event.claude: never seen (0 running chats)\n" +
			"ok last-event.codex: never seen (0 running chats)\n" +
			"ok last-event.opencode: never seen (0 running chats)\n" +
			"ok last-event.omp: never seen (0 running chats)\n" +
			"ok dead-hosts: none among 0 running chats\n" +
			"ok unjoined-chats: none among 0 running chats\n" +
			"ok unnamed-processes: none\n" +
			"ok missing-sessions.claude: all 0 running sessions recorded\n" +
			"ok missing-sessions.codex: not checked: codex keeps no list of running sessions crosschat can read\n" +
			"ok missing-sessions.opencode: not checked: opencode keeps no list of running sessions crosschat can read\n" +
			"ok missing-sessions.omp: not checked: omp keeps no list of running sessions crosschat can read\n" +
			"ok plugin.claude: claude is not on PATH; not needed unless you use it\n" +
			"ok plugin.codex: codex is not on PATH; not needed unless you use it\n" +
			"ok plugin.opencode: opencode is not on PATH; not needed unless you use it\n" +
			"ok plugin.omp: omp is not on PATH; not needed unless you use it\n" +
			"ok unclaimed-messages: none older than 60 s\n" + newRows +
			"ok codex-queue: codex is not on PATH; not needed unless you use Codex\n" + logRows()
		if code != 0 || out.String() != want {
			t.Fatalf("Run = %d\n%s\nwant 0\n%s", code, out.String(), want)
		}
	})
	t.Run("quiet engine, unrecorded session, old codex", func(t *testing.T) {
		codex := fakeCodex(t, 2)
		home := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", home)
		claudeState(t, home)
		start, err := proc.Start(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(home, "sessions"), 0o700)
		if err := os.WriteFile(filepath.Join(home, "sessions", strconv.Itoa(os.Getpid())+".json"), []byte(`{"sessionId":"unrecorded"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		db := filepath.Join(t.TempDir(), "crosschat.db")
		reg, err := registry.Open(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		old, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "old", HostPID: os.Getpid(), HostStart: start, At: at})
		if err != nil {
			t.Fatal(err)
		}
		reg.Close()
		var out bytes.Buffer
		code := Run(ctx, &out, io.Discard, false, "1.2.3", db, logSince)
		want := "ok binary: crosschat 1.2.3 at " + binary + "\n" +
			"ok database: " + db + ", schema 6\n" + noSettings() +
			"WARN last-event.claude: 2026-01-02 03:04:05 (1 running chats); nothing captured in 24 h — fix: check that the crosschat plugin's hooks are enabled in claude\n" +
			"ok last-event.codex: never seen (0 running chats)\n" +
			"ok last-event.opencode: never seen (0 running chats)\n" +
			"ok last-event.omp: never seen (0 running chats)\n" +
			"ok dead-hosts: none among 1 running chats\n" +
			"WARN unjoined-chats: 1 running chats have not loaded crosschat and take no messages yet: " + old.ChatID + " — fix: run crosschat join --all\n" +
			"ok unnamed-processes: none\n" +
			"WARN missing-sessions.claude: 1 of 1 running sessions are not recorded: unrecorded — fix: enable the crosschat plugin in those sessions; each is recorded at its next event\n" +
			"ok missing-sessions.codex: not checked: codex keeps no list of running sessions crosschat can read\n" +
			"ok missing-sessions.opencode: not checked: opencode keeps no list of running sessions crosschat can read\n" +
			"ok missing-sessions.omp: not checked: omp keeps no list of running sessions crosschat can read\n" +
			"WARN plugin.claude: could not ask claude for its plugins: " + home + `: claude plugin list --json: exec: "claude": executable file not found in $PATH ` + "\n" +
			"WARN plugin.codex: codex does not have the crosschat plugin on, so its chats take no messages: " + engine.Home("codex") + " (not set up yet) — fix: install it there: https://github.com/rezzminator/crosschat#install\n" +
			"ok plugin.opencode: opencode is not on PATH; not needed unless you use it\n" +
			"ok plugin.omp: omp is not on PATH; not needed unless you use it\n" +
			"ok unclaimed-messages: none older than 60 s\n" + newRows +
			"WARN codex-queue: " + codex + " queue --help failed: exit status 2: unknown subcommand queue — fix: update Codex; crosschat wakes Codex chats with codex queue\n" + logRows()
		if code != 0 || out.String() != want {
			t.Fatalf("Run = %d\n%s\nwant 0\n%s", code, out.String(), want)
		}
	})
	t.Run("codex queue present, json", func(t *testing.T) {
		codex := fakeCodex(t, 0)
		var out bytes.Buffer
		code := Run(ctx, &out, io.Discard, true, "1.2.3", filepath.Join(t.TempDir(), "crosschat.db"), logSince)
		var rows []Row
		if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) != 29 {
			t.Fatalf("Run --json output = %s, %v; want 29 rows", out.String(), err)
		}
		if want := (Row{"ok", "codex-queue", codex + " queue is available", ""}); code != 0 || rows[23] != want {
			t.Fatalf("Run --json = %d, row 24 %+v; want 0, %+v", code, rows[23], want)
		}
	})
	t.Run("database cannot open", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "file")
		os.WriteFile(blocker, nil, 0o600)
		var out bytes.Buffer
		if code := Run(ctx, &out, io.Discard, false, "1.2.3", filepath.Join(blocker, "crosschat.db"), logSince); code != 2 {
			t.Fatalf("Run with an unopenable database = %d\n%s\nwant 2", code, out.String())
		}
	})
}

func TestNewRowsWarn(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s-one", Name: "one", NameSource: "user"})
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", t.TempDir())
	if got, want := terminalBackend(), (Row{"WARN", "terminal", "no Herdr server runs and tmux is not on PATH: new chats start headless and capture, keys and space fail", "start Herdr or install tmux"}); got != want {
		t.Errorf("terminal without tmux = %+v; want %+v", got, want)
	}

	busy := []registry.Chat{
		{ChatID: "c-live", Hosting: registry.HostingHeadless, State: registry.StateBusy, RunnerPID: os.Getpid()},
		{ChatID: "c-idle", Hosting: registry.HostingHeadless, State: registry.StateIdle},
		{ChatID: "c-pane", Hosting: registry.HostingPane, State: registry.StateBusy},
		{ChatID: "c-stuck", Hosting: registry.HostingHeadless, State: registry.StateBusy},
	}
	busy[0].RunnerStart, _ = proc.Start(os.Getpid())
	if got, want := busyHeadless(busy), (Row{"FAIL", "busy-headless-chats", "1 busy with no live runner: c-stuck", "report this: reaping should have freed them; the next call to the chat starts its turn again"}); got != want {
		t.Errorf("busy headless chats = %+v; want %+v", got, want)
	}

	id, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: chat.ChatID, Body: "late", NextAt: time.Now().Add(-2 * time.Minute).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: chat.ChatID, Body: "soon", NextAt: time.Now().Add(-10 * time.Second).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if got, want := overdueSchedules(ctx, reg), (Row{"WARN", "overdue-schedules", "1 over 60 s late: schedule " + strconv.FormatInt(id, 10), "schedules fire when a crosschat command next runs; run crosschat ls"}); got != want {
		t.Errorf("overdue schedules = %+v; want %+v", got, want)
	}

	unclaimedOpsLimit = 0
	t.Cleanup(func() { unclaimedOpsLimit = 10_000 })
	askCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go reg.Ask(askCtx, chat.ChatID, "stop", "")
	var got Row
	for i := 0; i < 400; i++ {
		if got = unclaimedOps(ctx, reg); got.Status != "ok" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if want := (Row{"WARN", "unclaimed-ops", "1 older than 10 s: stop 1 for chat " + chat.ChatID, "the chat's own process takes its ops; a chat started without the crosschat plugin or hooks never does"}); got != want {
		t.Errorf("unclaimed ops = %+v; want %+v", got, want)
	}
}

func TestRunNamesTheProcessesWhoseChatCannotBeTold(t *testing.T) {
	fakeCodex(t, 0)
	// `sh -c` under the name codex: to a reader of the process table, a Codex chat with no thread yet.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := &exec.Cmd{Path: testjail.Unrestricted(t, "/bin/sh"), Args: []string{"codex", "-c", "read x"}, Env: append(os.Environ(), "CODEX_HOME="+t.TempDir()), Dir: dir}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
	var out bytes.Buffer
	code := Run(context.Background(), &out, io.Discard, false, "1.2.3", filepath.Join(t.TempDir(), "crosschat.db"), logSince)
	// The row lists every engine process on the machine, so only this test's own entry is told in advance.
	want := "codex process " + strconv.Itoa(cmd.Process.Pid) + ": its session cannot be told yet: 0 threads began in " + dir + " since it started"
	var listed []string
	for _, line := range strings.Split(out.String(), "\n") {
		if row, ok := strings.CutPrefix(line, "WARN unnamed-processes: "); ok {
			_, entries, _ := strings.Cut(row, " engine processes whose chat cannot be told: ")
			listed = strings.Split(entries, "; ")
		}
	}
	if code != 0 || !slices.Contains(listed, want) {
		t.Fatalf("Run = %d\n%s\nwant 0 and the unnamed-processes entry %q", code, out.String(), want)
	}
	// A scan that could not look never reads as none.
	broken := unnamedProcesses(nil, errors.New("no table"))
	if want := (Row{"WARN", "unnamed-processes", "not every running engine process could be read: no table", ""}); broken != want {
		t.Errorf("unnamed processes after a failed scan = %+v; want %+v", broken, want)
	}
}
