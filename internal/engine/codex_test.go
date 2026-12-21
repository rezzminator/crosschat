package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestCodexHostIsTheNearestAncestorNamedCodex(t *testing.T) {
	executableOf = func(pid int) (string, error) {
		if pid == 700 {
			return "/opt/bin/codex", nil
		}
		return "/bin/zsh", nil
	}
	t.Cleanup(func() { executableOf = proc.Executable })
	for _, tc := range []struct {
		name      string
		ancestors []proc.Process
		want      int
		err       string
	}{
		{"argv0 names codex", []proc.Process{{PID: 100, Args: []string{"sh", "-c"}}, {PID: 300, Args: []string{"/usr/local/bin/codex", "--no-daemon"}}, {PID: 400, Args: []string{"codex"}}}, 300, ""},
		{"executable names codex", []proc.Process{{PID: 100}, {PID: 700, Args: []string{"node"}}}, 700, ""},
		{"none named codex: the direct parent", []proc.Process{{PID: 100}, {PID: 200}}, 100, ""},
		{"no parent", nil, 0, "codex host: this process has no parent"},
	} {
		got, err := Codex{}.Host(tc.ancestors, "")
		if got.PID != tc.want || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("%s: Host = %d, %v; want %d, %q", tc.name, got.PID, err, tc.want, tc.err)
		}
	}
}

func TestCodexResumedIsTheThreadAfterResumeOnTheHostsCommandLine(t *testing.T) {
	const thread = "01a29932-2eb4-7822-8c04-c80fd2cd38f5"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"resume THREAD after global flags", []string{"/opt/bin/codex", "--disable", "memories", "resume", thread}, thread},
		{"flags between resume and THREAD", []string{"codex", "resume", "-m", "gpt", thread}, thread},
		{"resume --last names no thread", []string{"codex", "resume", "--last"}, ""},
		{"a thread id without resume", []string{"codex", thread}, ""},
		{"a fresh start", []string{"codex", "--no-daemon"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Codex{}).Resumed(proc.Process{PID: 9, Args: tc.args}); got != tc.want {
				t.Fatalf("Resumed(%q) = %q; want %q", tc.args, got, tc.want)
			}
		})
	}
}

func TestCodexRefreshReadsTheLastNameOfTheSessionIndex(t *testing.T) {
	home := t.TempDir()
	base := registry.Chat{ChatID: "c1", SessionID: "t1", Home: home, HostPID: 500, HostStart: "x"}
	named := base
	named.Name, named.NameSource = "beta", "engine"
	renamedByUser := named
	renamedByUser.NameSource = "user"
	line := func(id, name string) string {
		return `{"id":"` + id + `","thread_name":"` + name + `","updated_at":"2026-12-21T10:00:00Z"}` + "\n"
	}
	want := func(name string) registry.Event {
		return registry.Event{Kind: registry.Refresh, Engine: "codex", SessionID: "t1", HostPID: 500, HostStart: "x", Home: home, Name: name, NameSource: "engine"}
	}
	filler := strings.Repeat(line("t9", strings.Repeat("f", 200)), 400) // 80 KB: past the 64 KiB window
	for _, tc := range []struct {
		name  string
		index string // "" = no index file
		chat  registry.Chat
		want  registry.Event
	}{
		{"no index file: no change", "", base, registry.Event{}},
		{"no line of this thread: no change", line("t2", "other"), base, registry.Event{}},
		{"the last line of the thread wins", line("t1", "alpha") + line("t2", "other") + line("t1", "beta"), base, want("beta")},
		{"same name from the engine: no change", line("t1", "beta"), named, registry.Event{}},
		{"same name set by a user is taken as the engine's", line("t1", "beta"), renamedByUser, want("beta")},
		{"a torn last line is skipped", line("t1", "alpha") + `{"id":"t1","thread_na`, base, want("alpha")},
		{"older than the 64 KiB tail: not seen", line("t1", "alpha") + filler, base, registry.Event{}},
		{"newer than the 64 KiB tail: found", filler + line("t1", "gamma"), base, want("gamma")},
	} {
		os.Remove(filepath.Join(home, "session_index.jsonl"))
		if tc.index != "" {
			if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(tc.index), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := Codex{}.Refresh(context.Background(), tc.chat)
		if err != nil || got != tc.want {
			t.Errorf("%s: Refresh = %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
}

// fakeCodex writes a `codex` that records its arguments and CODEX_HOME in dir,
// then behaves as dir/mode says: "" delivers, "fail" exits 3 with stderr, "hang" sleeps.
func fakeCodex(t *testing.T, dir string) string {
	t.Helper()
	body := `#!/bin/sh
printf '%s\n' "$@" > "` + dir + `/args"
printf '%s' "$CODEX_HOME" > "` + dir + `/home"
mode=$(cat "` + dir + `/mode" 2>/dev/null)
case "$mode" in
fail) echo "queue is down" >&2; exit 3;;
hang) exec sleep 30;;
esac
echo "Queued message m1 for thread ${2#--thread=}."
`
	path := filepath.Join(dir, "codex")
	if err := testjail.WriteExecutable(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexWakeRunsTheHostsQueueCommandInTheChatsHome(t *testing.T) {
	dir := t.TempDir()
	fake := fakeCodex(t, dir)
	executableOf = func(pid int) (string, error) {
		if pid != 500 {
			return "", proc.ErrNoProcess
		}
		return fake, nil
	}
	t.Cleanup(func() { executableOf = proc.Executable })
	chat := registry.Chat{ChatID: "c1", SessionID: "t1", Home: "/scratch/codex-home", HostPID: 500}
	mode := func(m string) {
		if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(m), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	// A body starting with '-' stays the value of --message, never a flag.
	if err := (Codex{}).Wake(context.Background(), chat, "--help me"); err != nil {
		t.Fatalf("Wake = %v; want delivered", err)
	}
	if got, want := read("args"), "queue\n--thread=t1\n--message=--help me\n"; got != want {
		t.Errorf("fake codex arguments = %q; want %q", got, want)
	}
	if got := read("home"); got != "/scratch/codex-home" {
		t.Errorf("fake codex CODEX_HOME = %q; want the chat's home", got)
	}

	mode("fail")
	err := Codex{}.Wake(context.Background(), chat, "x")
	if want := "codex wake of chat c1: " + fake + " queue: exit status 3: queue is down"; err == nil || err.Error() != want {
		t.Errorf("Wake(exit 3) = %v; want %q", err, want)
	}

	mode("hang")
	codexQueueTimeout = 300 * time.Millisecond
	t.Cleanup(func() { codexQueueTimeout = 15 * time.Second })
	start := time.Now()
	err = Codex{}.Wake(context.Background(), chat, "x")
	if err == nil || !strings.Contains(err.Error(), "signal: killed") || time.Since(start) > 5*time.Second {
		t.Errorf("Wake(hang) = %v after %s; want a kill after the limit", err, time.Since(start))
	}

	chat.HostPID = 501
	if err := (Codex{}).Wake(context.Background(), chat, "x"); err == nil || err.Error() != "codex wake of chat c1: no such process" {
		t.Errorf("Wake(host gone) = %v; want the host lookup error", err)
	}
}

func TestCodexCallerIsTheThreadOfTheToolCallsMeta(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(`{"id":"t-new","thread_name":"fresh","updated_at":"x"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	known, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "t-known", HostPID: 900, HostStart: "h0"})
	if err != nil {
		t.Fatal(err)
	}
	host := proc.Process{PID: 900, Start: "h0"}

	got, err := Codex{}.Caller(ctx, reg, host, map[string]any{"threadId": "t-known"}, nil)
	if err != nil || got.ChatID != known.ChatID {
		t.Fatalf("Caller(known thread) = %+v, %v; want chat %s", got, err, known.ChatID)
	}
	got, err = Codex{}.Caller(ctx, reg, host, map[string]any{"threadId": "t-new"}, nil)
	if err != nil || got.SessionID != "t-new" || got.Name != "fresh" || got.NameSource != "engine" || got.HostPID != 900 || got.HostStart != "h0" || got.Home != home || got.ChatID == known.ChatID {
		t.Fatalf("Caller(new thread) = %+v, %v; want an adopted chat t-new named fresh on host 900", got, err)
	}
	if back, found, err := reg.BySession(ctx, "codex", "t-new"); err != nil || !found || back.ChatID != got.ChatID {
		t.Fatalf("registry after Caller(new thread) = %+v, %v, %v; want the adopted chat", back, found, err)
	}
	for _, meta := range []map[string]any{nil, {"threadId": ""}, {"threadId": 7}} {
		if c, err := (Codex{}).Caller(ctx, reg, host, meta, nil); err == nil || err.Error() != "codex caller: the tool call's _meta has no threadId" {
			t.Errorf("Caller(meta %v) = %+v, %v; want the no-threadId error", meta, c, err)
		}
	}
}
