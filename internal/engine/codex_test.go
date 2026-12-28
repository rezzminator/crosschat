package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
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
		{"an older unnamed line is no rename", line("t1", "") + line("t1", "beta"), base, want("beta")},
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

func TestCodexRefreshEndsABusyChatWhoseRolloutEndsInterrupted(t *testing.T) {
	home := t.TempDir()
	ev := func(typ string) string { return `{"type":"event_msg","payload":{"type":"` + typ + `"}}` + "\n" }
	abortedAt := `{"timestamp":"2026-01-02T10:00:00.000Z","type":"event_msg","payload":{"type":"turn_aborted"}}` + "\n"
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC).UnixMilli()
	for _, tc := range []struct {
		name     string
		rollout  string // "" = no rollout file
		state    string
		promptAt int64
		want     string
	}{
		{"interrupted turn", ev("task_started") + ev("turn_aborted"), registry.StateBusy, 0, registry.StateIdle},
		{"interrupted while waiting on a permission", ev("task_started") + ev("turn_aborted"), registry.StateWaiting, 0, registry.StateIdle},
		{"interrupt after the last prompt", ev("task_started") + abortedAt, registry.StateBusy, at, registry.StateIdle},
		{"a prompt typed after the interrupt, its turn not in the rollout yet", ev("task_started") + abortedAt, registry.StateBusy, at + 1, ""},
		{"a new turn after the interrupt", ev("turn_aborted") + ev("task_started"), registry.StateBusy, 0, ""},
		{"completed turn", ev("task_started") + ev("task_complete"), registry.StateBusy, 0, ""},
		{"torn last line is skipped", ev("task_started") + ev("turn_aborted") + `{"type":"event_ms`, registry.StateBusy, 0, registry.StateIdle},
		{"no rollout file", "", registry.StateBusy, 0, ""},
		{"idle chat is never read", ev("turn_aborted"), registry.StateIdle, 0, ""},
	} {
		path := filepath.Join(home, "rollout.jsonl")
		os.Remove(path)
		if tc.rollout != "" {
			if err := os.WriteFile(path, []byte(tc.rollout), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		c := registry.Chat{ChatID: "c1", SessionID: "t1", Home: home, HostPID: 500, HostStart: "x", State: tc.state, LastPromptAt: tc.promptAt, TranscriptPath: path}
		got, err := Codex{}.Refresh(context.Background(), c)
		if err != nil || got.State != tc.want {
			t.Errorf("%s: Refresh state = %q, %v; want %q", tc.name, got.State, err, tc.want)
		}
		if tc.want != "" && (got.Kind != registry.Refresh || got.SessionID != "t1" || got.HostPID != 500) {
			t.Errorf("%s: Refresh = %+v; want a refresh of t1", tc.name, got)
		}
	}
}

func TestCodexWakeTypesIntoThePaneAfterAnInterruptedTurn(t *testing.T) {
	for i, row := range []struct {
		name, composer, typed string
		err                   error
	}{
		{"empty input", "› ", "line one\n\nline -three\n", nil},
		{"a person's draft", "› half a thought", "", ErrInputHeld},
	} {
		t.Run(row.name, func(t *testing.T) {
			name := fmt.Sprintf("cc-codex-%d-%d", os.Getpid(), i)
			t.Setenv("CROSSCHAT_TMUX_SOCKET", name)
			t.Cleanup(func() { exec.Command("tmux", "-L", name, "kill-server").Run() })
			tmux, err := terminal.Pick("tmux")
			if err != nil {
				t.Fatalf("tmux is required: %v", err)
			}
			dir := t.TempDir()
			typed := filepath.Join(dir, "typed")
			ref, err := tmux.Spawn(context.Background(), terminal.Command{Argv: []string{"sh", "-c", "printf '\\n%s\\n\\n' \"$1\"; exec cat > " + typed, "sh", row.composer}}, "chat", "")
			if err != nil {
				t.Fatal(err)
			}
			rollout := filepath.Join(dir, "rollout.jsonl")
			if err := os.WriteFile(rollout, []byte(`{"type":"event_msg","payload":{"type":"turn_aborted"}}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			chat := registry.Chat{ChatID: "c1", SessionID: "t1", Terminal: string(ref), TranscriptPath: rollout}
			waitForScreen(t, tmux, ref, row.composer)
			if err := (Codex{}).Wake(context.Background(), chat, "line one\n\nline -three"); !errors.Is(err, row.err) {
				t.Fatalf("Wake = %v; want %v", err, row.err)
			}
			var got []byte
			for deadline := time.Now().Add(5 * time.Second); row.err == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if got, _ = os.ReadFile(typed); strings.HasSuffix(string(got), "-three\n") {
					break
				}
			}
			got, _ = os.ReadFile(typed)
			if string(got) != row.typed {
				t.Errorf("typed text in %s = %q; want %q", typed, got, row.typed)
			}
		})
	}
}

// waitForScreen waits until the pane shows text.
func waitForScreen(t *testing.T, b terminal.Backend, ref terminal.Ref, text string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		screen, err := b.Capture(context.Background(), ref, 0)
		if err == nil && strings.Contains(screen, strings.TrimSpace(text)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pane never showed %q: %q, %v", text, screen, err)
		}
	}
}

// fakeCodex writes a `codex` that records its arguments and CODEX_HOME in dir,
// refuses a thread with no rollout under $CODEX_HOME/sessions, as Codex does,
// then behaves as dir/mode says: "" delivers, "fail" exits 3 with stderr, "hang" sleeps.
func fakeCodex(t *testing.T, dir string) string {
	t.Helper()
	body := `#!/bin/sh
printf '%s\n' "$@" > "` + dir + `/args"
printf '%s' "$CODEX_HOME" > "` + dir + `/home"
ls "$CODEX_HOME"/sessions/*/*/*/rollout-*"${2#--thread=}".jsonl >/dev/null 2>&1 || { echo "no rollout found for thread" >&2; exit 1; }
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

// rolloutIn writes the rollout of thread in home.
func rolloutIn(t *testing.T, home, thread string) {
	t.Helper()
	day := filepath.Join(home, "sessions", "2026", "01", "02")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(day, "rollout-2026-01-02T03-04-05-"+thread+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Codex queues no message for a thread that has no rollout yet: the first prompt is typed.
func TestCodexWakeTypesTheFirstPrompt(t *testing.T) {
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	const waits = "this Codex chat has had no prompt yet: it takes messages from its first prompt on"
	dir := t.TempDir()
	fake := fakeCodex(t, dir)
	executableOf = func(int) (string, error) { return fake, nil }
	door := registry.TerminalFor
	t.Cleanup(func() { executableOf, registry.TerminalFor = proc.Executable, door })
	chat := registry.Chat{ChatID: "c1", SessionID: registry.PendingSession("c1"), Home: filepath.Join(dir, "home"), HostPID: 500, Terminal: "fake:1", State: registry.StateIdle}
	for _, row := range []struct {
		name   string
		change func(*registry.Chat)
		screen func(string) string
		draft  string
		typed  []string
		queued bool
		err    string
	}{
		{"no thread named yet", func(*registry.Chat) {}, codexInputScreen, "", []string{"hello"}, false, ""},
		{"beneath a promotion", func(*registry.Chat) {}, codexPromoScreen, "", []string{"hello"}, false, ""},
		{"a thread with no rollout", func(c *registry.Chat) { c.SessionID = thread }, codexInputScreen, "", []string{"hello"}, false, ""},
		{"a draft", func(*registry.Chat) {}, codexInputScreen, "half a", nil, false, waits},
		{"a trust dialog", func(*registry.Chat) {}, func(string) string { return "Trust this folder?\n\n› 1. Yes\n  2. No" }, "", nil, false, waits},
		{"a turn under way", func(c *registry.Chat) { c.State = registry.StateBusy }, codexInputScreen, "", nil, false, waits},
		{"no pane", func(c *registry.Chat) { c.Terminal = "" }, codexInputScreen, "", nil, false, waits},
		{"a pane nothing drives", func(c *registry.Chat) { c.Terminal = "none:1" }, codexInputScreen, "", nil, false, waits + ` (no terminal: "none:1")`},
		{"a prompt had", func(c *registry.Chat) { c.SessionID, c.PromptCount = thread, 1; rolloutIn(t, c.Home, thread) }, codexInputScreen, "", nil, true, ""},
		{"a rollout and no prompt known", func(c *registry.Chat) { c.SessionID = thread; rolloutIn(t, c.Home, thread) }, codexInputScreen, "", nil, true, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := chat
			c.Home = t.TempDir()
			row.change(&c)
			args := filepath.Join(dir, "args")
			if err := os.WriteFile(args, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			pane := &promptScreen{inputScreen: inputScreen{screen: row.screen, draft: row.draft}}
			registry.TerminalFor = func(ref terminal.Ref, owner proc.Process) (terminal.Backend, error) {
				if ref != "fake:1" {
					return terminal.For(ref, owner)
				}
				return pane, nil
			}
			err := Codex{}.Wake(context.Background(), c, "hello")
			if got := fmt.Sprint(err); got != row.err && (row.err != "" || err != nil) {
				t.Errorf("Wake = %v; want %q", err, row.err)
			}
			if errors.Is(err, ErrInputHeld) != (row.err != "") {
				t.Errorf("Wake = %v; held %v", err, row.err != "")
			}
			if !slices.Equal(pane.typed, row.typed) {
				t.Errorf("typed %q; want %q", pane.typed, row.typed)
			}
			want := ""
			if row.queued {
				want = "queue\n--thread=" + thread + "\n--message=hello\n"
			}
			if raw, err := os.ReadFile(args); err != nil || string(raw) != want {
				t.Errorf("codex ran with %q, %v; want %q", raw, err, want)
			}
		})
	}
}

// promptScreen is an inputScreen that takes prompts.
type promptScreen struct {
	inputScreen
	typed []string
}

func (s *promptScreen) Prompt(_ context.Context, _ terminal.Ref, text string) error {
	s.typed = append(s.typed, text)
	return nil
}

func TestCodexWakeRunsTheHostsQueueCommandInTheChatsHome(t *testing.T) {
	dir := t.TempDir()
	codexHome := t.TempDir()
	rolloutIn(t, codexHome, "01a29999-e416-70e2-ac69-01475838b635")
	fake := fakeCodex(t, dir)
	executableOf = func(pid int) (string, error) {
		if pid != 500 {
			return "", proc.ErrNoProcess
		}
		return fake, nil
	}
	t.Cleanup(func() { executableOf = proc.Executable })
	chat := registry.Chat{ChatID: "c1", SessionID: "01a29999-e416-70e2-ac69-01475838b635", Home: codexHome, HostPID: 500, PromptCount: 1}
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
	if got, want := read("args"), "queue\n--thread=01a29999-e416-70e2-ac69-01475838b635\n--message=--help me\n"; got != want {
		t.Errorf("fake codex arguments = %q; want %q", got, want)
	}
	if got := read("home"); got != codexHome {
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

	mode("ok")
	chat.HostPID = 0 // a chat of the shared app server
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := (Codex{}).Wake(context.Background(), chat, "shared"); err != nil {
		t.Fatalf("Wake(no host) = %v; want delivered through the codex on PATH", err)
	}
	if got, want := read("args"), "queue\n--thread=01a29999-e416-70e2-ac69-01475838b635\n--message=shared\n"; got != want {
		t.Errorf("fake codex arguments = %q; want %q", got, want)
	}

	chat.HostPID = 501
	if err := (Codex{}).Wake(context.Background(), chat, "x"); err == nil || err.Error() != "codex wake of chat c1: no such process" {
		t.Errorf("Wake(host gone) = %v; want the host lookup error", err)
	}
}

func TestCodexCallerIsTheThreadOfTheToolCallsMeta(t *testing.T) {
	ctx := context.Background()
	const fresh, aside = "01a29999-e416-70e2-ac69-01475838b635", "01a29999-e999-70e2-ac69-01475838b635"
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(`{"id":"`+fresh+`","thread_name":"fresh","updated_at":"x"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-2026-12-21T18-00-00-"+fresh+".jsonl"), nil, 0o600); err != nil {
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
	// A side conversation, which Codex keeps no rollout of, speaks for the chat it is beside.
	got, err = Codex{}.Caller(ctx, reg, host, map[string]any{"threadId": aside}, nil)
	if err != nil || got.ChatID != known.ChatID || got.SessionID != "t-known" || got.State != registry.StateIdle {
		t.Fatalf("Caller(thread without a rollout) = %+v, %v; want chat %s on t-known", got, err, known.ChatID)
	}
	got, err = Codex{}.Caller(ctx, reg, host, map[string]any{"threadId": fresh}, nil)
	if err != nil || got.SessionID != fresh || got.Name != "fresh" || got.NameSource != "engine" || got.HostPID != 900 || got.HostStart != "h0" || got.Home != home || got.ChatID == known.ChatID {
		t.Fatalf("Caller(new thread) = %+v, %v; want an adopted chat of the new thread named fresh on host 900", got, err)
	}
	if back, found, err := reg.BySession(ctx, "codex", fresh); err != nil || !found || back.ChatID != got.ChatID {
		t.Fatalf("registry after Caller(new thread) = %+v, %v, %v; want the adopted chat", back, found, err)
	}
	for _, meta := range []map[string]any{nil, {"threadId": ""}, {"threadId": 7}} {
		if c, err := (Codex{}).Caller(ctx, reg, host, meta, nil); err == nil || err.Error() != "codex caller: the tool call's _meta has no threadId" {
			t.Errorf("Caller(meta %v) = %+v, %v; want the no-threadId error", meta, c, err)
		}
	}
}

func TestCodexLauncherCommandLines(t *testing.T) {
	const id = "01a29966-5e24-7c02-b0ec-b3c051c34cdd"
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	pending := registry.Chat{ChatID: id, SessionID: registry.PendingSession(id), Directory: "/work/demo", Model: "gpt-5.6-luna", Effort: "low"}
	resumed := registry.Chat{ChatID: id, SessionID: thread}
	spec := launch.Spec{Bin: "/opt/codex", Args: []string{"--add-dir", "/x"}, Dir: "/spec/dir"}
	c := Codex{}
	for _, row := range []struct {
		name string
		run  func() (terminal.Command, error)
		want string
	}{
		{"new", func() (terminal.Command, error) { return c.Interactive(pending, launch.Spec{}, "") }, "codex -C /work/demo --no-daemon -m gpt-5.6-luna -c model_reasoning_effort=low"},
		{"new in the spec's folder with args and a prompt", func() (terminal.Command, error) { return c.Interactive(pending, spec, "-hi") }, "/opt/codex -C /spec/dir --no-daemon -m gpt-5.6-luna -c model_reasoning_effort=low --add-dir /x -- -hi"},
		{"new with arguments of its first start", func() (terminal.Command, error) {
			return c.Interactive(pending, launch.Spec{Args: []string{"--x"}, First: []string{"-C", "/there", "resume", "--last"}}, "")
		}, "codex --no-daemon -m gpt-5.6-luna -c model_reasoning_effort=low --x -C /there resume --last"},
		{"resume on a remote server", func() (terminal.Command, error) {
			return c.Interactive(resumed, launch.Spec{Args: []string{"--remote", "ws://x"}}, "")
		}, "codex resume " + thread + " --remote ws://x"},
		{"resume", func() (terminal.Command, error) { return c.Interactive(resumed, spec, "") }, "/opt/codex resume " + thread + " --no-daemon --add-dir /x"},
		{"resume with a prompt", func() (terminal.Command, error) { return c.Interactive(resumed, launch.Spec{}, "hi") }, "codex resume " + thread + " --no-daemon -- hi"},
		{"first turn", func() (terminal.Command, error) { return c.Turn(pending, spec, "do it") }, "/opt/codex exec --json --skip-git-repo-check -C /spec/dir -m gpt-5.6-luna -c model_reasoning_effort=low --add-dir /x -- do it"},
		{"next turn", func() (terminal.Command, error) { return c.Turn(resumed, spec, "again") }, "/opt/codex exec resume " + thread + " --json --skip-git-repo-check --add-dir /x -- again"},
		{"empty turn", func() (terminal.Command, error) { return c.Turn(resumed, spec, "") }, "error: codex turn: no text"},
		{"fork", func() (terminal.Command, error) { return c.Fork(resumed, pending, spec, false, "") }, "/opt/codex fork " + thread + " --no-daemon -m gpt-5.6-luna -c model_reasoning_effort=low --add-dir /x"},
		{"fork with a prompt", func() (terminal.Command, error) { return c.Fork(resumed, resumed, launch.Spec{}, false, "go") }, "codex fork " + thread + " --no-daemon -- go"},
		{"headless fork", func() (terminal.Command, error) { return c.Fork(resumed, resumed, launch.Spec{}, true, "go") }, "codex exec fork " + thread + " --json --skip-git-repo-check -- go"},
		{"headless fork without a prompt", func() (terminal.Command, error) { return c.Fork(resumed, resumed, launch.Spec{}, true, "") }, "error: codex fork: a headless fork needs a prompt"},
		{"fork of a pending chat", func() (terminal.Command, error) { return c.Fork(pending, pending, spec, false, "") }, "error: codex cannot fork " + id + ": it has no thread yet"},
	} {
		cmd, err := row.run()
		got := strings.Join(cmd.Argv, " ")
		if err != nil {
			got = "error: " + err.Error()
		}
		if got != row.want {
			t.Errorf("%s: %q; want %q", row.name, got, row.want)
		}
	}
}

func TestCodexTurnResult(t *testing.T) {
	const started = `{"type":"thread.started","thread_id":"01a29999-e416-70e2-ac69-01475838b635"}` + "\n"
	for _, row := range []struct {
		name, stdout                       string
		session, answer, turnError, errMsg string
	}{
		{"answer", started + `{"type":"turn.started"}` + "\n" + `{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"alpha","phase":"final_answer"}}` + "\n" + `{"type":"turn.completed","usage":{"input_tokens":1}}`, "01a29999-e416-70e2-ac69-01475838b635", "alpha", "", ""},
		{"final answer after a commentary message", started + `{"type":"item.completed","item":{"type":"agent_message","text":"working","phase":"commentary"}}` + "\n" + `{"type":"item.completed","item":{"type":"agent_message","text":"done","phase":"final_answer"}}` + "\n" + `{"type":"item.completed","item":{"type":"error","message":"a notice"}}`, "01a29999-e416-70e2-ac69-01475838b635", "done", "", ""},
		{"message without a phase", started + `{"type":"item.completed","item":{"type":"agent_message","text":"plain"}}`, "01a29999-e416-70e2-ac69-01475838b635", "plain", "", ""},
		{"failed turn", started + `{"type":"item.completed","item":{"type":"error","message":"fallback metadata"}}` + "\n" + `{"type":"error","message":"model not supported"}` + "\n" + `{"type":"turn.failed","error":{"message":"The 'x' model is not supported"}}`, "01a29999-e416-70e2-ac69-01475838b635", "", "The 'x' model is not supported", ""},
		{"error event alone", started + `{"type":"error","message":"stream closed"}`, "01a29999-e416-70e2-ac69-01475838b635", "", "stream closed", ""},
		{"error event the turn recovered from", started + `{"type":"error","message":"Reconnecting... 1/5"}` + "\n" + `{"type":"item.completed","item":{"type":"agent_message","text":"done","phase":"final_answer"}}` + "\n" + `{"type":"turn.completed","usage":{"input_tokens":1}}`, "01a29999-e416-70e2-ac69-01475838b635", "done", "", ""},
		{"stray text lines are skipped", "WARNING: x\n" + started + `{"type":"item.completed","item":{"type":"agent_message","text":"ok","phase":"final_answer"}}`, "01a29999-e416-70e2-ac69-01475838b635", "ok", "", ""},
		{"no thread", `oops`, "", "", "", "codex turn result: no thread.started event in the output"},
	} {
		s, a, te, err := Codex{}.TurnResult([]byte(row.stdout))
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if s != row.session || a != row.answer || te != row.turnError || msg != row.errMsg {
			t.Errorf("%s: TurnResult = %q %q %q %q; want %q %q %q %q", row.name, s, a, te, msg, row.session, row.answer, row.turnError, row.errMsg)
		}
	}
}

func TestCodexRenameAppendsOneLineUnderTheIndexLock(t *testing.T) {
	home := t.TempDir()
	index := filepath.Join(home, "session_index.jsonl")
	const old = `{"id":"other","thread_name":"keep","updated_at":"2026-12-21T10:00:00Z"}` + "\n"
	if err := os.WriteFile(index, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	c := registry.Chat{ChatID: "c1", SessionID: "01a29999-e416-70e2-ac69-01475838b635", Home: home}
	if err := (Codex{}).Rename(context.Background(), c, "worker one"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(index)
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 || lines[0]+"\n" != old || !strings.HasPrefix(lines[1], `{"id":"01a29999-e416-70e2-ac69-01475838b635","thread_name":"worker one","updated_at":"20`) || !strings.HasSuffix(string(raw), "Z\"}\n") {
		t.Fatalf("session index after the rename = %q; want the old line then one whole new line", raw)
	}
	if name, err := CodexName(home, c.SessionID); err != nil || name != "worker one" {
		t.Fatalf("CodexName after the rename = %q, %v; want worker one", name, err)
	}

	// A held lock is waited for, then reported with the index named.
	lock, err := os.OpenFile(index+".lock", os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	codexIndexLockWait = 100 * time.Millisecond
	defer func() { codexIndexLockWait = 5 * time.Second }()
	err = (Codex{}).Rename(context.Background(), c, "blocked")
	if err == nil || !strings.HasPrefix(err.Error(), "codex rename of chat c1: lock "+index+".lock: ") {
		t.Fatalf("Rename under a held lock = %v; want the lock named", err)
	}
	if after, _ := os.ReadFile(index); string(after) != string(raw) {
		t.Fatalf("a refused rename changed the index: %q", after)
	}

	pending := registry.Chat{ChatID: "c2", SessionID: registry.PendingSession("c2")}
	var noRoute *ErrNoRoute
	if err := (Codex{}).Rename(context.Background(), pending, "x"); !errors.As(err, &noRoute) {
		t.Fatalf("Rename of a pending chat = %v; want ErrNoRoute", err)
	}
}

func TestCodexHasNoRouteToInterruptOrRetune(t *testing.T) {
	var noRoute *ErrNoRoute
	c := registry.Chat{ChatID: "c1", SessionID: "s"}
	if err := (Codex{}).Interrupt(context.Background(), c); !errors.As(err, &noRoute) || noRoute.What != "interrupt" {
		t.Errorf("Interrupt = %v; want ErrNoRoute for interrupt", err)
	}
	if err := (Codex{}).Retune(context.Background(), c, "m", "e"); !errors.As(err, &noRoute) || noRoute.What != "retune" {
		t.Errorf("Retune = %v; want ErrNoRoute for retune", err)
	}
	if err := (Codex{}).Stop(context.Background(), registry.Chat{Hosting: registry.HostingHeadless, HostPID: 1}); err != nil {
		t.Errorf("Stop of a headless chat = %v; want nothing to do", err)
	}
}

// A name the index holds after the one the chat goes by is a person's /rename; any other is the engine's word.
func TestCodexRefreshTakesARenameOverTheChatsOwnName(t *testing.T) {
	c := registry.Chat{ChatID: "c1", SessionID: "01a29999-e416-70e2-ac69-01475838b635", Home: t.TempDir(), Name: "born", NameSource: "user"}
	for _, step := range []struct{ write, source string }{{"older", "engine"}, {"born", "engine"}, {"mine", "user"}} { // "older" is Codex's title, so "mine" is none
		if err := (Codex{}).Rename(context.Background(), c, step.write); err != nil {
			t.Fatal(err)
		}
		e, err := Codex{}.Refresh(context.Background(), c)
		if err != nil || e.Name != step.write || e.NameSource != step.source {
			t.Errorf("Refresh once the index says %q = name %q from %q, %v; want it from %q", step.write, e.Name, e.NameSource, err, step.source)
		}
	}
	// Codex titles a thread itself in its first turn, at times just after it was named.
	for _, row := range []struct {
		before string // the name the index held before the chat's own
		at     string
		source string
	}{{"", "2026-01-02T10:00:30Z", "engine"}, {"", "2026-01-02T10:00:31Z", "user"}, {"first title", "2026-01-02T10:00:01Z", "user"}, {"", "x", "user"}} {
		index := ""
		for _, line := range [][2]string{{row.before, "2026-01-02T09:59:59Z"}, {"born", "2026-01-02T10:00:00Z"}, {"titled", row.at}} {
			if line[0] != "" {
				index += fmt.Sprintf(`{"id":%q,"thread_name":%q,"updated_at":%q}`+"\n", c.SessionID, line[0], line[1])
			}
		}
		if err := os.WriteFile(filepath.Join(c.Home, "session_index.jsonl"), []byte(index), 0o600); err != nil {
			t.Fatal(err)
		}
		e, err := Codex{}.Refresh(context.Background(), c)
		if err != nil || e.Name != "titled" || e.NameSource != row.source {
			t.Errorf("Refresh of a title written at %s, after %q = name %q from %q, %v; want it from %q", row.at, row.before, e.Name, e.NameSource, err, row.source)
		}
	}
}
