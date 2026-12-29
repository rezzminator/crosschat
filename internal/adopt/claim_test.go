package adopt

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// waiting is the script of an engine that runs until the test ends.
const waiting = "sleep 600 & read x; kill $!"

// engineBin is a shell named engine: to a reader of the process table it is that engine.
func engineBin(t *testing.T, engine string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), engine)
	if err := os.Symlink(testjail.Unrestricted(t, "/bin/sh"), path); err != nil {
		t.Fatal(err)
	}
	return path
}

// running is the script of a shell that runs bin, which runs body, as a child of its own.
func running(bin, body string) string {
	return fmt.Sprintf("'%s' -c '%s' --no-daemon; :", bin, strings.ReplaceAll(body, "'", `'\''`))
}

// gate is a script step that holds until open is called.
func gate(t *testing.T) (step string, open func()) {
	t.Helper()
	path, open := fifo(t)
	return fmt.Sprintf("read x < '%s'; ", path), open
}

// fifo is a file whose reader holds until open is called.
func fifo(t *testing.T) (path string, open func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, func() {
		t.Helper()
		if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// seatHost runs a shell that is no engine over script until the test ends, as pfm's seat host runs one.
func seatHost(t *testing.T, env []string, script string) proc.Process {
	t.Helper()
	cmd := &exec.Cmd{Path: testjail.Unrestricted(t, "/bin/sh"), Args: []string{"pfm", "-c", script}, Env: append(os.Environ(), env...), Dir: t.TempDir()}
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
	return proc.Process{PID: cmd.Process.Pid, Start: start}
}

// descend is the child of p that shows engine as its program.
func descend(t *testing.T, p proc.Process, engine string) proc.Process {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		all, err := proc.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range all {
			if len(c.Args) == 0 || filepath.Base(c.Args[0]) != engine {
				continue
			}
			if up, err := proc.Ancestors(c.PID); err == nil && len(up) > 0 && up[0].PID == p.PID {
				return c
			}
		}
	}
	t.Fatalf("process %d started no %s within 10 s", p.PID, engine)
	return proc.Process{}
}

// hosted is a chat crosschat started in pane %7, whose recorded process is a seat host running script.
func hosted(t *testing.T, reg *registry.Registry, engine, homeVar, script string) (registry.Chat, proc.Process) {
	t.Helper()
	ctx := context.Background()
	c, err := reg.Mint(ctx, registry.Chat{Engine: engine, Name: "dock"})
	if err != nil {
		t.Fatal(err)
	}
	p := seatHost(t, []string{homeVar, "CROSSCHAT_CHAT=" + c.ChatID, "TMUX=/tmp/invented/default,1,0", "TMUX_PANE=%7"}, script)
	pane, kept := "tmux:/tmp/invented/default:%7", "kept"
	if c, err = reg.Set(ctx, c.ChatID, registry.Patch{Host: &p, Terminal: &pane, Launch: &kept}); err != nil {
		t.Fatal(err)
	}
	return c, p
}

// kept is what of a chat its launch gave it, and where it runs.
func kept(c registry.Chat) string {
	return fmt.Sprint([]any{c.ChatID, c.HostPID, c.HostStart, c.Origin, c.Name, c.Launch, c.Terminal, c.SessionID, c.State})
}

// onlyChat fails unless chats is want alone, now run by p on session.
func onlyChat(t *testing.T, chats []registry.Chat, want registry.Chat, p proc.Process, session string) {
	t.Helper()
	want.HostPID, want.HostStart, want.SessionID = p.PID, p.Start, session
	got := make([]string, len(chats))
	for i, c := range chats {
		got[i] = kept(c)
	}
	if !slices.Equal(got, []string{kept(want)}) {
		t.Fatalf("running chats =\n %v\nwant\n %v", got, []string{kept(want)})
	}
}

// A launcher that runs the engine as its own child is the recorded host until the engine is known.
func TestScanClaimsTheChatWhoseHostRunsTheEngine(t *testing.T) {
	const thread = "01a29999-e416-70e2-ac69-01475838b635"
	for _, first := range []string{"the scan", "codex's own event"} {
		t.Run(first+" first", func(t *testing.T) {
			reg, home, bin := openTemp(t), t.TempDir(), engineBin(t, "codex")
			minted, host := hosted(t, reg, "codex", "CODEX_HOME="+home, running(bin, waiting))
			codex := descend(t, host, "codex")
			event := func() {
				t.Helper()
				e := registry.Event{Kind: registry.Start, Engine: "codex", SessionID: thread, Source: "startup", HostPID: codex.PID, HostStart: codex.Start, ChatID: minted.ChatID, Terminal: minted.Terminal}
				if _, err := reg.Record(context.Background(), e); err != nil {
					t.Fatal(err)
				}
			}
			if first == "the scan" {
				onlyChat(t, scanned(t, reg), minted, codex, minted.SessionID)
			}
			event()
			onlyChat(t, scanned(t, reg), minted, codex, thread)
		})
	}
}

func TestScanClaimsOnlyTheWaitingChatOfItsOwnPane(t *testing.T) {
	end := func(reason string) func(*testing.T, *registry.Registry, registry.Chat) error {
		return func(_ *testing.T, reg *registry.Registry, c registry.Chat) error {
			_, err := reg.Record(context.Background(), registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: reason})
			return err
		}
	}
	for _, row := range []struct {
		name  string
		spoil func(*testing.T, *registry.Registry, registry.Chat) error
		verb  string // the engine's subcommand, one that shows no chat
	}{
		{"an ended chat", end("killed"), ""},
		{"a replaced chat", end("replaced"), ""},
		{"a chat in another pane", func(_ *testing.T, reg *registry.Registry, c registry.Chat) error {
			other := "tmux:/tmp/invented/default:%8"
			_, err := reg.Set(context.Background(), c.ChatID, registry.Patch{Terminal: &other})
			return err
		}, ""},
		{"a chat with a session", func(_ *testing.T, reg *registry.Registry, c registry.Chat) error {
			_, err := reg.Record(context.Background(), registry.Event{Kind: registry.Prompt, Engine: c.Engine, SessionID: "s1", ChatID: c.ChatID, Prompt: "go"})
			return err
		}, ""},
		{"a live chat of an unrelated process", func(t *testing.T, reg *registry.Registry, c registry.Chat) error {
			other := engineProcess(t, nil, "unrelated")
			_, err := reg.Set(context.Background(), c.ChatID, registry.Patch{Host: &other})
			return err
		}, ""},
		{name: "an engine that shows no chat", verb: "exec", spoil: func(*testing.T, *registry.Registry, registry.Chat) error { return nil }},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			reg, home, bin := openTemp(t), t.TempDir(), engineBin(t, "codex")
			held, open := gate(t) // the engine starts once the chat stands as the row has it
			script := running(bin, waiting)
			if row.verb != "" {
				script = fmt.Sprintf("'%s' -c '%s' %s; :", bin, waiting, row.verb)
			}
			minted, host := hosted(t, reg, "codex", "CODEX_HOME="+home, held+script)
			if err := row.spoil(t, reg, minted); err != nil {
				t.Fatal(err)
			}
			before, err := reg.Get(ctx, minted.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			open()
			descend(t, host, "codex")
			scanned(t, reg)
			after, err := reg.Get(ctx, minted.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			if kept(after) != kept(before) {
				t.Errorf("chat =\n %v\nwant it untouched\n %v", kept(after), kept(before))
			}
		})
	}
}

func TestScanKeepsTwoCodexOfOneFolderTwoChats(t *testing.T) {
	reg, home, bin, dir := openTemp(t), t.TempDir(), engineBin(t, "codex"), t.TempDir()
	var want []string
	for range 2 {
		c, host := hosted(t, reg, "codex", "CODEX_HOME="+home, fmt.Sprintf("cd '%s' && %s", dir, running(bin, waiting)))
		codex := descend(t, host, "codex")
		c.HostPID, c.HostStart = codex.PID, codex.Start
		want = append(want, kept(c))
	}
	var got []string
	for _, c := range scanned(t, reg) {
		got = append(got, kept(c))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("running chats =\n %v\nwant\n %v", got, want)
	}
}

// A codex run from inside the chat inherits its environment and descends from its host.
func TestScanGivesTheChatToItsOwnEngineNotOneRunInsideIt(t *testing.T) {
	reg, home, bin := openTemp(t), t.TempDir(), engineBin(t, "codex")
	minted, host := hosted(t, reg, "codex", "CODEX_HOME="+home, running(bin, running(bin, waiting)))
	outer := descend(t, host, "codex")
	inner := descend(t, outer, "codex")
	scanned(t, reg)
	c, err := reg.Get(context.Background(), minted.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	if c.HostPID != outer.PID || c.HostStart != outer.Start {
		t.Errorf("host = %d (inner %d); want the chat's own codex %d", c.HostPID, inner.PID, outer.PID)
	}
}

// Claude names its session from the start, so its first scan already finds the chat its environment names.
func TestScanKeepsOneRecordForAClaudeItsHostRuns(t *testing.T) {
	reg, home, bin := openTemp(t), t.TempDir(), engineBin(t, "claude")
	minted, host := hosted(t, reg, "claude", "CLAUDE_CONFIG_DIR="+home, running(bin, waiting))
	claude := descend(t, host, "claude")
	claudeSession(t, home, claude, "s1", "idle")
	minted.Name = "pier" // the name Claude gives its session
	onlyChat(t, scanned(t, reg), minted, claude, "s1")
}
