package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// fakeCodex puts a codex on an otherwise empty PATH whose `queue --help`
// exits with code.
func fakeCodex(t *testing.T, code int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "codex")
	body := "#!/bin/sh\necho 'unknown subcommand queue'\nexit " + strconv.Itoa(code) + "\n"
	if err := testjail.WriteExecutable(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return path
}

func TestRunReportsEachCheck(t *testing.T) {
	ctx := context.Background()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("healthy and empty", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		db := filepath.Join(t.TempDir(), "crosschat.db")
		var out bytes.Buffer
		code := Run(ctx, &out, false, "1.2.3", db)
		want := "ok binary: crosschat 1.2.3 at " + binary + "\n" +
			"ok database: " + db + ", schema 1\n" +
			"ok last event claude: never seen (0 running chats)\n" +
			"ok last event codex: never seen (0 running chats)\n" +
			"ok last event opencode: never seen (0 running chats)\n" +
			"ok dead hosts: none among 0 running chats\n" +
			"ok missing claude sessions: all 0 running sessions recorded\n" +
			"ok missing codex sessions: not checked: codex keeps no list of running sessions crosschat can read\n" +
			"ok missing opencode sessions: not checked: opencode keeps no list of running sessions crosschat can read\n" +
			"ok unclaimed messages: none older than 60 s\n" +
			"ok codex queue: codex is not on PATH; not needed unless you use Codex\n"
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
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "old", HostPID: os.Getpid(), HostStart: start, At: at}); err != nil {
			t.Fatal(err)
		}
		reg.Close()
		var out bytes.Buffer
		code := Run(ctx, &out, false, "1.2.3", db)
		want := "ok binary: crosschat 1.2.3 at " + binary + "\n" +
			"ok database: " + db + ", schema 1\n" +
			"WARN last event claude: 2026-01-02 03:04:05 (1 running chats); nothing captured in 24 h — fix: check that the crosschat plugin's hooks are enabled in claude\n" +
			"ok last event codex: never seen (0 running chats)\n" +
			"ok last event opencode: never seen (0 running chats)\n" +
			"ok dead hosts: none among 1 running chats\n" +
			"WARN missing claude sessions: 1 of 1 running sessions are not recorded: unrecorded — fix: enable the crosschat plugin in those sessions; each is recorded at its next event\n" +
			"ok missing codex sessions: not checked: codex keeps no list of running sessions crosschat can read\n" +
			"ok missing opencode sessions: not checked: opencode keeps no list of running sessions crosschat can read\n" +
			"ok unclaimed messages: none older than 60 s\n" +
			"WARN codex queue: " + codex + " queue --help failed: exit status 2: unknown subcommand queue — fix: update Codex; crosschat wakes Codex chats with codex queue\n"
		if code != 1 || out.String() != want {
			t.Fatalf("Run = %d\n%s\nwant 1\n%s", code, out.String(), want)
		}
	})
	t.Run("codex queue present, json", func(t *testing.T) {
		codex := fakeCodex(t, 0)
		var out bytes.Buffer
		code := Run(ctx, &out, true, "1.2.3", filepath.Join(t.TempDir(), "crosschat.db"))
		var rows []Row
		if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) != 11 {
			t.Fatalf("Run --json output = %s, %v; want 11 rows", out.String(), err)
		}
		if want := (Row{"ok", "codex queue", codex + " queue is available", ""}); code != 0 || rows[10] != want {
			t.Fatalf("Run --json = %d, last row %+v; want 0, %+v", code, rows[10], want)
		}
	})
	t.Run("database cannot open", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "file")
		os.WriteFile(blocker, nil, 0o600)
		var out bytes.Buffer
		if code := Run(ctx, &out, false, "1.2.3", filepath.Join(blocker, "crosschat.db")); code != 2 {
			t.Fatalf("Run with an unopenable database = %d\n%s\nwant 2", code, out.String())
		}
	})
}
