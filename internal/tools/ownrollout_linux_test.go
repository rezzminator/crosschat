package tools

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
	"github.com/rezzminator/crosschat/internal/waker"
)

// A starting Codex reads old rollouts: the chat stays on its own thread, with
// no prompt yet, and a message to it is typed into its pane.
func TestAskOfAFreshCodexScreenReadingAnOldRolloutIsTypedIntoIt(t *testing.T) {
	const own, foreign = "01a29999-e416-70e2-ac69-01475838b635", "01a10000-0000-7000-8000-000000000001"
	testjail.HostTable(t)
	ctx := context.Background()
	reg, _ := fleet(t)
	shortWaits(t)
	fresh := adopt.Fresh
	t.Cleanup(func() { adopt.Fresh = fresh })
	adopt.Fresh = 0
	term := &fakeTerminal{screen: codexRecap}
	withFakes(t, term)
	dock, err := reg.Mint(ctx, registry.Chat{Engine: "codex", Name: "dock", Terminal: "fake:7"})
	if err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, s := range []string{`CREATE TABLE threads (id TEXT, rollout_path TEXT, created_at INTEGER, updated_at INTEGER, source TEXT, cwd TEXT)`,
		fmt.Sprintf(`INSERT INTO threads VALUES ('%s','',%d,%d,'cli','%s')`, own, now, now, dir)} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	old := filepath.Join(t.TempDir(), "rollout-2026-01-02T03-04-05-"+foreign+".jsonl")
	if err := os.WriteFile(old, []byte(`{"type":"session_meta","payload":{"id":"`+foreign+`","cwd":"/work/elsewhere","source":"cli"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := os.Open(old)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	codexProcess(t, dir, []*os.File{read}, []string{"CODEX_HOME=" + home, "CROSSCHAT_CHAT=" + dock.ChatID})

	if _, err := adopt.Scan(ctx, reg); err != nil {
		t.Fatal(err)
	}
	c, err := reg.Get(ctx, dock.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "thread", c.SessionID, own)
	expect(t, "transcript", c.TranscriptPath, "")
	expect(t, "no prompt yet", c.Unprompted(), true)

	term.typed = func() {
		for _, e := range []registry.Event{{Kind: registry.Prompt, Prompt: "hello"}, {Kind: registry.Stop, Answer: "hi back"}} {
			e.Engine, e.SessionID, e.At = "codex", own, time.Now().Add(time.Millisecond)
			if _, err := reg.Record(ctx, e); err != nil {
				t.Error(err)
			}
		}
	}
	short, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	joined := make(chan struct{})
	go func() { // the worker the message starts, run here
		defer close(joined)
		for short.Err() == nil {
			if m, err := reg.Unclaimed(short, -1000); err == nil && len(m) > 0 {
				if err := WorkJoin(short, reg, dock.ChatID); err != nil {
					t.Error(err)
				}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	res, err := Run(short, reg, nil, "ask", []byte(`{"to":"dock","message":"hello","timeout":20,"settle":0}`))
	cancel()
	<-joined
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "answer", res.Text, "hi back")
	expect(t, "typed", len(typed(term.took())), 1)
}

// codexProcess runs a shell in dir until the test ends, with files open: to a reader of the process table it is a
// codex started with args.
func codexProcess(t *testing.T, dir string, files []*os.File, env []string, args ...string) proc.Process {
	t.Helper()
	codex := &exec.Cmd{Path: "/bin/sh", Args: append([]string{"codex", "-c", "read x"}, args...), Dir: dir, ExtraFiles: files, Env: append(os.Environ(), env...)}
	in, err := codex.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := codex.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = codex.Wait() })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		all, err := proc.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range all {
			if p.PID == codex.Process.Pid && len(p.Args) > 0 && p.Args[0] == "codex" {
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d never showed its arguments", codex.Process.Pid)
		}
	}
}

// Codex starts crosschat's MCP child before the first prompt and runs its hooks from that prompt on: the child ties
// the process to its chat and types the mail as that prompt.
func TestAskOfACodexWhoseAdapterRunsTypesTheFirstPromptOnce(t *testing.T) {
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	for _, row := range []struct {
		name    string
		created bool
		screen  string
		err     string
	}{
		{"created", true, codexEmpty, ""},
		{"typed by hand", false, codexEmpty, ""},
		{"held by a dialog", true, codexTrust, "not delivered, the message waits: " + firstPrompt},
	} {
		t.Run(row.name, func(t *testing.T) {
			testjail.HostTable(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			reg, _ := fleet(t)
			shortWaits(t)
			grace, fresh := heldGrace, adopt.Fresh
			t.Cleanup(func() { heldGrace, adopt.Fresh = grace, fresh })
			heldGrace, adopt.Fresh = 20*time.Millisecond, 0
			term := &fakeTerminal{screen: row.screen}
			withFakes(t, term)
			registry.TerminalFor = func(terminal.Ref, proc.Process) (terminal.Backend, error) { return term, nil }
			env := []string{"CODEX_HOME=" + t.TempDir(), "TMUX=/tmp/invented/default,1,0", "TMUX_PANE=%7"}
			dock := ""
			if row.created {
				c, err := reg.Mint(ctx, registry.Chat{Engine: "codex", Name: "dock", Terminal: "fake:7"})
				if err != nil {
					t.Fatal(err)
				}
				dock = c.ChatID
				env = append(env, "CROSSCHAT_CHAT="+dock)
			}
			host := codexProcess(t, t.TempDir(), nil, env, "--no-daemon")
			term.typed = func() {
				for _, e := range []registry.Event{{Kind: registry.Start, Source: "startup"}, {Kind: registry.Prompt, Prompt: "hello"}, {Kind: registry.Stop, Answer: "hi back"}} {
					e.Engine, e.SessionID, e.HostPID, e.HostStart, e.At = "codex", thread, host.PID, host.Start, time.Now().Add(time.Millisecond)
					c, err := reg.Record(ctx, e)
					if err != nil {
						t.Error(err)
						return
					}
					msgs, err := reg.Claim(ctx, c.ChatID, registry.ByHook)
					expect(t, "hook drain", len(msgs), 0)
					expect(t, "hook drain error", err, nil)
				}
			}
			work, stop := context.WithCancel(ctx)
			ran := make(chan struct{})
			go func() {
				defer close(ran)
				_ = waker.Run(work, reg, engine.Codex{}, host, engine.Codex{}.Wake, waker.PerformOf(engine.Codex{})) // ends with stop
			}()
			defer func() { stop(); <-ran }()
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				chats, err := reg.OnHost(ctx, "codex", host.PID, host.Start)
				if err != nil {
					t.Fatal(err)
				}
				if len(chats) == 1 {
					if dock == "" {
						dock = chats[0].ChatID
					}
					expect(t, "chat of the process", chats[0].ChatID, dock)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d chats on process %d after 5 s; want 1", len(chats), host.PID)
				}
			}
			res, err := Run(ctx, reg, nil, "ask", []byte(`{"to":"`+dock+`","message":"hello","timeout":20,"settle":0}`))
			if row.err != "" {
				if !errors.Is(err, ErrAskUndelivered) {
					t.Fatalf("ask = %v; want %v", err, ErrAskUndelivered)
				}
				expect(t, "ask", res.Data.(askData).Error, row.err)
				expect(t, "typed", len(typed(term.took())), 0)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expect(t, "answer", res.Text, "hi back")
			expect(t, "typed", typed(term.took()), []string{`prompt ` + map[bool]string{true: "fake:7", false: "tmux:/tmp/invented/default:%7"}[row.created] + ` "hello\n\n— crosschat message from a shell (tester); it has no reply address."`})
			m, err := reg.Message(ctx, res.Data.(askData).MessageID)
			expect(t, "attempts", m.Attempts, 1)
			expect(t, "message error", err, nil)
		})
	}
}
