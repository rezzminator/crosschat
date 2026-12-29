package adopt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) {
	Fresh = 0
	os.Exit(testjail.Run(m))
}

func openTemp(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := registry.Open(context.Background(), filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	return reg
}

// engineProcess runs a shell under argv until the test ends, with env added
// to this process's: to a reader of the process table it is that engine.
func engineProcess(t *testing.T, env []string, argv ...string) proc.Process {
	t.Helper()
	return shellProcess(t, testjail.Unrestricted(t, "/bin/sh"), env, argv...)
}

// shellProcess is engineProcess run by the shell at path.
func shellProcess(t *testing.T, path string, env []string, argv ...string) proc.Process {
	t.Helper()
	return scriptProcess(t, path, "sleep 600 & read x; kill $!", env, argv...)
}

// forkedScript keeps a child that runs no program of its own, so it shows its parent's arguments.
const forkedScript = "exec 3<&0; (read y <&3) & read x"

// scriptProcess is shellProcess running script.
func scriptProcess(t *testing.T, path, script string, env []string, argv ...string) proc.Process {
	t.Helper()
	// `sh -c` ignores the words after its script but $0
	cmd := &exec.Cmd{Path: path, Args: append([]string{argv[0], "-c", script}, argv[1:]...), Env: append(os.Environ(), env...), Dir: t.TempDir()}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
	start, err := proc.Start(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	p := proc.Process{PID: cmd.Process.Pid, Start: start}
	// the kernel shows a program's arguments only just after exec returns, and its
	// environment only after those: a scan reads both
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		all, err := proc.List()
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(all, func(o proc.Process) bool { return o.PID == p.PID && len(o.Args) > 0 }) {
			shown, err := proc.Env(p.PID)
			if errors.Is(err, fs.ErrPermission) {
				return p // as much as a scan will ever see of it
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(shown) > 0 {
				return p
			}
		}
	}
	t.Fatalf("process %d never showed its arguments and environment", p.PID)
	return p
}

// childOf is the process p started.
func childOf(t *testing.T, p proc.Process) proc.Process {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		all, err := proc.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range all {
			if up, err := proc.Ancestors(c.PID); err == nil && len(up) > 0 && up[0].PID == p.PID {
				return c
			}
		}
	}
	t.Fatalf("process %d started none within 10 s", p.PID)
	return proc.Process{}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// claudeSession writes the sessions file of p in home.
func claudeSession(t *testing.T, home string, p proc.Process, session, status string) {
	t.Helper()
	write(t, filepath.Join(home, "sessions", fmt.Sprint(p.PID)+".json"),
		fmt.Sprintf(`{"sessionId":%q,"cwd":"/work/pier","startedAt":%d,"kind":"interactive","name":"pier","nameSource":"user","status":%q,"messagingSocketPath":"/tmp/pier.sock"}`, session, time.Now().UnixMilli(), status))
}

func scanned(t *testing.T, reg *registry.Registry) []registry.Chat {
	t.Helper()
	if _, err := Scan(context.Background(), reg); err != nil {
		t.Fatal(err)
	}
	all, err := reg.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// about is the doubts of unnamed that name p.
func about(unnamed []error, engine string, p proc.Process) (out []string) {
	for _, u := range unnamed {
		if strings.HasPrefix(u.Error(), fmt.Sprintf("%s process %d: ", engine, p.PID)) {
			out = append(out, u.Error())
		}
	}
	return out
}

func TestScanRecordsAChatNoHookReportedAndFollowsIt(t *testing.T) {
	ctx := context.Background()
	reg, home := openTemp(t), t.TempDir()
	p := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + home, "TMUX=/tmp/invented/default,1,0", "TMUX_PANE=%7"}, "claude")
	claudeSession(t, home, p, "s1", "idle")
	log := filepath.Join(home, "projects", "pier", "s1.jsonl")
	write(t, log, `{"type":"user","timestamp":"2026-01-02T03:00:00Z","message":{"content":"Paint the pier"}}
{"type":"assistant","timestamp":"2026-01-02T03:00:09Z","message":{"model":"m1","stop_reason":"end_turn","content":[{"type":"text","text":"Painted"}]}}
`)
	all := scanned(t, reg)
	if len(all) != 1 {
		t.Fatalf("running chats after a scan = %+v; want one", all)
	}
	c := all[0]
	got := []any{c.Engine, c.SessionID, c.Name, c.State, c.Directory, c.Home, c.TranscriptPath, c.HostPID, c.HostStart, c.Terminal, c.Wake, c.Model, c.LastPrompt, c.LastAnswer, c.LastAnswerAt, c.Origin}
	want := []any{"claude", "s1", "pier", "idle", "/work/pier", home, log, p.PID, p.Start, "tmux:/tmp/invented/default:%7", "/tmp/pier.sock", "m1", "Paint the pier", "Painted", int64(1767322809000), "adopted"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("adopted chat =\n %v\nwant\n %v", got, want)
	}
	spec, err := launch.Decode(c.Launch)
	if err != nil || spec.Env["CLAUDE_CONFIG_DIR"] != home {
		t.Errorf("launch = %+v, %v; want its home kept", spec, err)
	}
	if at, err := reg.LastEvent(ctx, "claude"); err != nil || at != 0 {
		t.Errorf("last event = %d, %v; want 0: no hook reported", at, err)
	}

	if again := scanned(t, reg); len(again) != 1 || again[0] != c {
		t.Errorf("a second scan with nothing new = %+v; want the row untouched %+v", again, c)
	}
	claudeSession(t, home, p, "s1", "busy")
	if now := scanned(t, reg); now[0].ChatID != c.ChatID || now[0].State != "busy" {
		t.Errorf("after it turned busy = %+v; want the same chat, busy", now)
	}
	claudeSession(t, home, p, "s2", "idle") // a /clear
	if now := scanned(t, reg); len(now) != 1 || now[0].ChatID != c.ChatID || now[0].SessionID != "s2" || now[0].State != "idle" || now[0].LastAnswer != "Painted" {
		t.Errorf("after a /clear = %+v; want chat %s on s2", now, c.ChatID)
	}

	// Its own end event stands while the process is still on its way out.
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: "s2", Source: "prompt_input_exit"}); err != nil {
		t.Fatal(err)
	}
	if now := scanned(t, reg); len(now) != 0 {
		t.Errorf("after its end = %+v; want none running", now)
	}
	// Resumed in another process, the same chat runs again.
	q := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + home}, "claude")
	claudeSession(t, home, q, "s2", "idle")
	if now := scanned(t, reg); len(now) != 1 || now[0].ChatID != c.ChatID || now[0].HostPID != q.PID {
		t.Errorf("resumed elsewhere = %+v; want chat %s on process %d", now, c.ChatID, q.PID)
	}
	// Its own adapter's events are the record; one outside it (a server chats
	// share) only delivers its mail.
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name          string
		adapter       proc.Process
		status, state string
	}{
		{"served from outside", proc.Process{PID: os.Getpid(), Start: start}, "busy", "busy"},
		{"loaded", childOf(t, q), "idle", "busy"},
	} {
		if err := reg.Load(ctx, "claude", q, row.adapter); err != nil {
			t.Fatal(err)
		}
		claudeSession(t, home, q, "s2", row.status)
		if now := scanned(t, reg); now[0].State != row.state {
			t.Errorf("%s: state %s after it turned %s; want %s", row.name, now[0].State, row.status, row.state)
		}
	}
}

// Claude names a chat's transcript at its start and writes the file with the
// first prompt.
func TestScanTakesAChatWhoseTranscriptIsNotWrittenYetAsSilent(t *testing.T) {
	reg, home := openTemp(t), t.TempDir()
	p := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + home}, "claude")
	claudeSession(t, home, p, "s1", "idle")
	log := filepath.Join(home, "projects", "pier", "s1.jsonl")
	if _, err := reg.Record(context.Background(), registry.Event{
		Kind: registry.Start, Source: "startup", Engine: "claude", SessionID: "s1", Home: home,
		TranscriptPath: log, HostPID: p.PID, HostStart: p.Start,
	}); err != nil {
		t.Fatal(err)
	}
	claudeSession(t, home, p, "s1", "busy")
	if all := scanned(t, reg); len(all) != 1 || all[0].State != "busy" || all[0].TranscriptPath != log || all[0].LastPrompt != "" {
		t.Fatalf("before the file exists = %+v; want one busy chat that said nothing", all)
	}
	write(t, log, `{"type":"user","timestamp":"2026-01-02T03:00:00Z","message":{"content":"Paint the pier"}}`+"\n")
	if all := scanned(t, reg); len(all) != 1 || all[0].LastPrompt != "Paint the pier" {
		t.Errorf("once it is written = %+v; want its prompt", all)
	}
}

// A hook tells crosschat of a chat but not of its command line, and the
// adapter a chat loads keeps the scan off its row: neither may cost the flags
// a restart needs.
func TestScanLearnsHowAChatItsHooksReportedWasStarted(t *testing.T) {
	ctx := context.Background()
	for _, loaded := range []bool{false, true} {
		t.Run(fmt.Sprintf("adapter loaded %v", loaded), func(t *testing.T) {
			reg, home := openTemp(t), t.TempDir()
			p := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + home}, "claude", "--settings", `{"a":1}`)
			claudeSession(t, home, p, "s1", "idle")
			hooked, err := reg.Record(ctx, registry.Event{
				Kind: registry.Start, Source: "startup", Engine: "claude", SessionID: "s1", Home: home, Directory: "/work/pier",
				Name: "pier", NameSource: "user", Wake: "/tmp/pier.sock", State: "idle", HostPID: p.PID, HostStart: p.Start,
			})
			if err != nil {
				t.Fatal(err)
			}
			if loaded {
				if err := reg.Load(ctx, "claude", p, childOf(t, p)); err != nil {
					t.Fatal(err)
				}
			}
			all := scanned(t, reg)
			if len(all) != 1 || all[0].ChatID != hooked.ChatID {
				t.Fatalf("running chats = %+v; want chat %s alone", all, hooked.ChatID)
			}
			spec, err := launch.Decode(all[0].Launch)
			if err != nil || !slices.Equal(spec.Args, []string{"--settings", `{"a":1}`}) || spec.Env["CLAUDE_CONFIG_DIR"] != home {
				t.Errorf("launch = %+v, %v; want its settings and its home", spec, err)
			}
		})
	}
}

// Codex names a thread only with the first prompt; its process and pane are known before.
func TestScanTiesACodexWithNoPromptYetToItsProcess(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name    string
		args    []string
		created bool   // crosschat started it
		hosted  bool   // and knows its process, not its pane, as new --here leaves it
		loaded  bool   // its adapter runs
		forked  bool   // one of its forks has yet to run its own program
		doubt   string // why no chat is told, "" for one
	}{
		{name: "created", created: true},
		{name: "created, adapter loaded", created: true, loaded: true},
		{name: "created in this terminal", created: true, hosted: true},
		{name: "created in this terminal, adapter loaded", created: true, hosted: true, loaded: true},
		{name: "typed by hand"},
		{name: "typed by hand, adapter loaded", loaded: true},
		{name: "about to run a tool", forked: true},
		{name: "a picker", args: []string{"resume"}, doubt: "it shows no chat of its own yet"},
		{name: "started with a prompt", args: []string{"draw a pier"}, doubt: "it shows no chat of its own yet"},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, home := openTemp(t), t.TempDir()
			env := []string{"CODEX_HOME=" + home, "TMUX=/tmp/invented/default,1,0", "TMUX_PANE=%7"}
			var minted registry.Chat
			if row.created {
				var err error
				if minted, err = reg.Mint(ctx, registry.Chat{Engine: "codex", Name: "dock"}); err != nil {
					t.Fatal(err)
				}
				env = append(env, "CROSSCHAT_CHAT="+minted.ChatID)
			}
			argv := append([]string{"codex", "--no-daemon"}, row.args...)
			var p proc.Process
			if row.forked {
				p = scriptProcess(t, testjail.Unrestricted(t, "/bin/sh"), forkedScript, env, argv...)
				childOf(t, p)
			} else {
				p = engineProcess(t, env, argv...)
			}
			if row.hosted {
				if _, err := reg.Set(ctx, minted.ChatID, registry.Patch{Host: &p}); err != nil {
					t.Fatal(err)
				}
			}
			if row.loaded {
				if err := reg.Load(ctx, "codex", p, childOf(t, p)); err != nil {
					t.Fatal(err)
				}
			}
			first := scanned(t, reg)
			if row.doubt != "" {
				unnamed, err := Scan(ctx, reg)
				want := fmt.Sprintf("codex process %d: its session cannot be told yet: %s", p.PID, row.doubt)
				if own := about(unnamed, "codex", p); err != nil || len(own) != 1 || own[0] != want || len(first) != 0 {
					t.Fatalf("unnamed %q, %v, chats %+v; want %q and no chat", own, err, first, want)
				}
				return
			}
			if len(first) != 1 {
				t.Fatalf("running chats = %+v; want one", first)
			}
			c := first[0]
			if row.created && c.ChatID != minted.ChatID {
				t.Errorf("chat %s; want the one crosschat started, %s", c.ChatID, minted.ChatID)
			}
			got := []any{c.HostPID, c.HostStart, c.Terminal, c.Home, c.Pending(), c.Unprompted(), c.State}
			want := []any{p.PID, p.Start, "tmux:/tmp/invented/default:%7", home, true, true, "idle"}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("chat =\n %v\nwant\n %v", got, want)
			}
			if again := scanned(t, reg); len(again) != 1 || again[0] != c {
				t.Errorf("a second scan = %+v; want the row untouched %+v", again, c)
			}
			// Closed by the person, its process still on its way out.
			if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "codex", SessionID: c.SessionID, Source: "killed"}); err != nil {
				t.Fatal(err)
			}
			if after := scanned(t, reg); len(after) != 0 {
				t.Errorf("running after its end = %+v; want none", after)
			}
		})
	}
}

func TestScanLeavesOtherProcessesAlone(t *testing.T) {
	for _, row := range []struct {
		name string
		env  []string
		file bool
	}{
		{"another HOME", []string{"HOME=/invented"}, true},
		{"another crosschat state", []string{"CROSSCHAT_STATE=/invented/state"}, true},
		{"crosschat's own helper", []string{"CROSSCHAT_OFF=1"}, true},
		{"no sessions file", nil, false},
	} {
		reg, home := openTemp(t), t.TempDir()
		p := engineProcess(t, append([]string{"CLAUDE_CONFIG_DIR=" + home}, row.env...), "claude")
		if row.file {
			claudeSession(t, home, p, "s1", "idle")
		}
		if got := scanned(t, reg); len(got) != 0 {
			t.Errorf("%s: recorded %+v; want nothing", row.name, got)
		}
	}
}

func TestScanTakesAProcessThatEndsUnderItForNoChat(t *testing.T) {
	reg, home := openTemp(t), t.TempDir()
	p := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + home}, "claude")
	claudeSession(t, home, p, "s1", "idle")
	t.Cleanup(func() { environment = proc.Env })
	environment = func(pid int) (map[string]string, error) {
		if pid == p.PID { // the kernel still lists it, its environment is gone
			return nil, proc.ErrNoProcess
		}
		return proc.Env(pid)
	}
	if got := scanned(t, reg); len(got) != 0 {
		t.Errorf("recorded %+v; want nothing", got)
	}
}

func TestScanBindsAMintedChatAndNamesWhatItCannotTell(t *testing.T) {
	ctx := context.Background()
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	reg, home := openTemp(t), t.TempDir()
	minted, err := reg.Mint(ctx, registry.Chat{Engine: "codex", Name: "dock"})
	if err != nil {
		t.Fatal(err)
	}
	engineProcess(t, []string{"CODEX_HOME=" + home, "CROSSCHAT_CHAT=" + minted.ChatID}, "codex", "resume", thread)
	write(t, filepath.Join(home, "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-"+thread+".jsonl"),
		`{"type":"session_meta","payload":{"id":"`+thread+`","cwd":"/work/dock","source":"cli"}}
{"type":"event_msg","payload":{"type":"task_started"}}
`)
	got := scanned(t, reg)
	if len(got) != 1 || got[0].ChatID != minted.ChatID || got[0].SessionID != thread || got[0].Name != "dock" || got[0].Directory != "/work/dock" {
		t.Fatalf("scan = %+v; want chat %s on thread %s", got, minted.ChatID, thread)
	}
	blank := engineProcess(t, []string{"CODEX_HOME=" + t.TempDir()}, "codex")
	unnamed, err := Scan(ctx, reg)
	if own := about(unnamed, "codex", blank); err != nil || len(own) != 1 || !strings.HasPrefix(own[0], fmt.Sprintf("codex process %d: its session cannot be told yet", blank.PID)) {
		t.Errorf("unnamed = %v, %v; want process %d once", unnamed, err, blank.PID)
	}
	broken := t.TempDir()
	p := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + broken}, "claude")
	write(t, filepath.Join(broken, "sessions", fmt.Sprint(p.PID)+".json"), "{")
	if _, err := Scan(ctx, reg); err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("read the chat of claude process %d: ", p.PID)) {
		t.Errorf("a malformed sessions file: error %v; want one naming process %d", err, p.PID)
	}
}

func TestScanRecordsTheChatWhoseSharedAdapterEndsUnderIt(t *testing.T) {
	ctx := context.Background()
	reg, home := openTemp(t), t.TempDir()
	p := engineProcess(t, []string{"CLAUDE_CONFIG_DIR=" + home}, "claude")
	claudeSession(t, home, p, "s1", "idle")
	other := engineProcess(t, nil, "adapter")
	if err := reg.Load(ctx, "claude", p, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ancestors = proc.Ancestors })
	ancestors = func(pid int) ([]proc.Process, error) {
		if pid == other.PID {
			return nil, proc.ErrNoProcess
		}
		return proc.Ancestors(pid)
	}
	if got := scanned(t, reg); len(got) != 1 || got[0].SessionID != "s1" {
		t.Errorf("recorded %+v; want session s1", got)
	}
}
