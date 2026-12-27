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

const newRows = "ok unclaimed-ops: none older than 10 s\n" +
	"ok busy-headless-chats: every busy headless chat has a live runner\n" +
	"ok overdue-schedules: none over 60 s late\n" +
	"ok terminal: tmux is available\n"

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
			"ok database: " + db + ", schema 5\n" +
			"ok last-event.claude: never seen (0 running chats)\n" +
			"ok last-event.codex: never seen (0 running chats)\n" +
			"ok last-event.opencode: never seen (0 running chats)\n" +
			"ok dead-hosts: none among 0 running chats\n" +
			"ok unjoined-chats: none among 0 running chats\n" +
			"ok unnamed-processes: none\n" +
			"ok missing-sessions.claude: all 0 running sessions recorded\n" +
			"ok missing-sessions.codex: not checked: codex keeps no list of running sessions crosschat can read\n" +
			"ok missing-sessions.opencode: not checked: opencode keeps no list of running sessions crosschat can read\n" +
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
			"ok database: " + db + ", schema 5\n" +
			"WARN last-event.claude: 2026-01-02 03:04:05 (1 running chats); nothing captured in 24 h — fix: check that the crosschat plugin's hooks are enabled in claude\n" +
			"ok last-event.codex: never seen (0 running chats)\n" +
			"ok last-event.opencode: never seen (0 running chats)\n" +
			"ok dead-hosts: none among 1 running chats\n" +
			"WARN unjoined-chats: 1 running chats have not loaded crosschat and take no messages yet: " + old.ChatID + " — fix: run crosschat join --all\n" +
			"ok unnamed-processes: none\n" +
			"WARN missing-sessions.claude: 1 of 1 running sessions are not recorded: unrecorded — fix: enable the crosschat plugin in those sessions; each is recorded at its next event\n" +
			"ok missing-sessions.codex: not checked: codex keeps no list of running sessions crosschat can read\n" +
			"ok missing-sessions.opencode: not checked: opencode keeps no list of running sessions crosschat can read\n" +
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
		if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) != 22 {
			t.Fatalf("Run --json output = %s, %v; want 22 rows", out.String(), err)
		}
		if want := (Row{"ok", "codex-queue", codex + " queue is available", ""}); code != 0 || rows[16] != want {
			t.Fatalf("Run --json = %d, row 17 %+v; want 0, %+v", code, rows[16], want)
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
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"codex", "-c", "read x"}, Env: append(os.Environ(), "CODEX_HOME="+t.TempDir()), Dir: dir}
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
