//go:build herdrlive && linux

package terminal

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

	"github.com/rezzminator/crosschat/internal/proc"
)

// liveHerdr is a real Herdr server of this test's own: its home, configuration
// and socket sit in dir, and none of the caller's Herdr variables reach it.
type liveHerdr struct {
	t    *testing.T
	dir  string
	bin  string
	cmd  *exec.Cmd
	done chan struct{}
}

func (l *liveHerdr) env() []string {
	return []string{"HOME=" + l.dir, "XDG_RUNTIME_DIR=" + l.dir, "PATH=/usr/bin:/bin", "SHELL=/bin/sh", "TERM=xterm-256color", "LANG=C.UTF-8", "HERDR_SOCKET_PATH=" + l.socket()}
}

func (l *liveHerdr) socket() string { return filepath.Join(l.dir, "h.sock") }

func (l *liveHerdr) start() {
	l.t.Helper()
	l.cmd = exec.Command(l.bin, "server")
	l.cmd.Env, l.cmd.Dir = l.env(), l.dir
	if err := l.cmd.Start(); err != nil {
		l.t.Fatal(err)
	}
	done, cmd := make(chan struct{}), l.cmd
	l.done = done
	go func() { cmd.Wait(); close(done) }()
	environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", l.cmd.Process.Pid))
	if err != nil {
		l.t.Fatal(err)
	}
	for _, kv := range strings.Split(string(environ), "\x00") {
		if strings.HasPrefix(kv, "HERDR_") && kv != "HERDR_SOCKET_PATH="+l.socket() {
			l.t.Fatalf("the private server inherited %s", kv)
		}
	}
	l.poll("the server answers", func() bool { return (herdrClient{l.socket()}).usable(context.Background()) == nil })
}

func (l *liveHerdr) stop() {
	stop := exec.Command(l.bin, "server", "stop")
	stop.Env = l.env()
	out, err := stop.CombinedOutput()
	select {
	case <-l.done:
	case <-time.After(10 * time.Second):
		l.t.Errorf("herdr server stop = %v, %s; the server still ran", err, out)
		l.cmd.Process.Kill()
		<-l.done
	}
	// After a handoff the server is a process this test did not start.
	l.poll("the server is gone", func() bool {
		return errors.Is((herdrClient{l.socket()}).usable(context.Background()), errHerdrDown)
	})
}

func (l *liveHerdr) poll(what string, cond func() bool) {
	l.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	l.t.Fatalf("not within 10 s: %s", what)
}

// pane is what the server says of ref's terminal now.
func (l *liveHerdr) pane(ref Ref) herdrPane {
	l.t.Helper()
	p, err := herdrBackend{herdr: herdrClient{l.socket()}}.pane(context.Background(), ref)
	if err != nil {
		l.t.Fatal(err)
	}
	return p
}

func (l *liveHerdr) owner(ref Ref) proc.Process {
	l.t.Helper()
	pid, err := herdrClient{l.socket()}.root(context.Background(), l.pane(ref).PaneID)
	if err != nil {
		l.t.Fatal(err)
	}
	start, err := proc.Start(pid)
	if err != nil {
		l.t.Fatal(err)
	}
	return proc.Process{PID: pid, Start: start}
}

// Every act of the contract on a real Herdr server.
// Run: go test -tags herdrlive -run Live ./internal/terminal
func TestLiveHerdr(t *testing.T) {
	bin, err := exec.LookPath("herdr")
	if err != nil {
		t.Fatalf("herdr is required: %v", err)
	}
	dir, err := os.MkdirTemp("", "hl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l := &liveHerdr{t: t, dir: dir, bin: bin}
	l.start()
	t.Cleanup(func() { l.stop() })
	t.Setenv("HERDR_SOCKET_PATH", l.socket())
	ctx := context.Background()
	b, err := Pick("auto")
	if err != nil || b == nil || b.Name() != "herdr" {
		t.Fatalf("Pick(auto) beside a running Herdr = %v, %v; want herdr", b, err)
	}
	project := filepath.Join(dir, "shop")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// typed runs a program that asks for pastes and stores every byte it is given.
	typed := func(name string) (Command, func() string) {
		file := filepath.Join(dir, name)
		return Command{Dir: project, Env: map[string]string{"A": "two words", "B": ""}, Argv: []string{"sh", "-c", `echo "$A|${B-unset}|$PWD"; stty raw -echo; printf '\033[?2004h'; exec cat > "$1"`, "sh", file}},
			func() string { raw, _ := os.ReadFile(file); return string(raw) }
	}
	screen := "two words||" + project
	await := func(what string, got func() string, want string) {
		t.Helper()
		last := ""
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if last = got(); last == want {
				return
			}
		}
		t.Fatalf("%s = %q; want %q", what, last, want)
	}
	cmd, input := typed("one")
	ref, err := b.Spawn(ctx, cmd, "first", "")
	if err != nil {
		t.Fatal(err)
	}
	neighbour, err := b.Spawn(ctx, Command{Argv: []string{"cat"}, Dir: project}, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	owner := l.owner(ref)
	if b, err = For(ref, owner); err != nil {
		t.Fatal(err)
	}
	capture := func() string { s, _ := b.Capture(ctx, ref, 0); return s }
	await("screen", capture, screen)

	// here is the pane found from inside, by the environment Herdr gave the process.
	here := func(p proc.Process) Ref {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", p.PID))
		if err != nil {
			t.Fatal(err)
		}
		got, err := Of(ctx, p, func(k string) string {
			for _, kv := range strings.Split(string(raw), "\x00") {
				if v, ok := strings.CutPrefix(kv, k+"="); ok {
					return v
				}
			}
			return ""
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	expect(t, "the pane found from inside", here(owner), ref)

	if err := b.Prompt(ctx, ref, "one\r\ntwo é"); err != nil {
		t.Fatal(err)
	}
	await("prompt", input, "\x1b[200~one\ntwo é\x1b[201~\r")
	if err := b.Keys(ctx, ref, []string{"Escape", "C-c", "S-Up", "BTab", "BSpace", "Home", "NPage", "hi"}, false, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	await("keys", input, "\x1b[200~one\ntwo é\x1b[201~\r\x1b\x03\x1b[1;2A\x1b[Z\x7f\x1b[H\x1b[6~hi")

	// Moves change the pane id, never the ref.
	was := l.pane(ref)
	if err := b.Place(ctx, ref, "other"); err != nil {
		t.Fatal(err)
	}
	if now := l.pane(ref); now.WorkspaceID == was.WorkspaceID || now.PaneID == was.PaneID {
		t.Errorf("pane after Place = %+v; want another workspace and id than %+v", now, was)
	}
	expect(t, "the pane found from inside after a move", here(owner), ref)
	if err := b.Place(ctx, ref, ""); err != nil {
		t.Fatal(err)
	}
	expect(t, "workspace after Place into the default space", l.pane(ref).WorkspaceID, was.WorkspaceID)
	if _, err := b.Show(ctx, ref, neighbour); err != nil {
		t.Fatal(err)
	}
	focused := func(ref Ref) bool {
		var out struct {
			Pane struct{ Focused bool }
		}
		if err := (herdrClient{l.socket()}).call(ctx, herdrAsk, "pane.get", map[string]any{"pane_id": l.pane(ref).PaneID}, &out); err != nil {
			t.Fatal(err)
		}
		return out.Pane.Focused
	}
	expect(t, "focused after Show", focused(ref), true)

	// Shown from outside Herdr: the attach command draws the pane's screen.
	attach, err := b.Show(ctx, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	attach[slices.Index(attach, "herdr")] = bin
	const pty = "import fcntl, os, pty, struct, sys, termios\npid, fd = pty.fork()\nif pid == 0:\n    fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack('HHHH', 40, 120, 0, 0))\n    os.execvp(sys.argv[1], sys.argv[1:])\nwhile True:\n    try: b = os.read(fd, 65536)\n    except OSError: break\n    if not b: break\n    os.write(1, b)\n"
	drawn := filepath.Join(dir, "drawn")
	file, err := os.Create(drawn)
	if err != nil {
		t.Fatal(err)
	}
	client := exec.Command("python3", append([]string{"-c", pty}, attach...)...)
	client.Env, client.Stdout = append(l.env(), "HERDR_ENV=1"), file
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	l.poll("the attached client draws the screen", func() bool { raw, _ := os.ReadFile(drawn); return strings.Contains(string(raw), "two words||") })
	client.Process.Kill()
	client.Wait()
	file.Close()

	label := func() string {
		var out struct {
			Tab struct{ Label string }
		}
		if err := (herdrClient{l.socket()}).call(ctx, herdrAsk, "tab.get", map[string]any{"tab_id": l.pane(ref).TabID}, &out); err != nil {
			t.Fatal(err)
		}
		return out.Tab.Label
	}
	if err := b.Rename(ctx, ref, "renamed"); err != nil {
		t.Fatal(err)
	}
	expect(t, "tab label after Rename", label(), "renamed")

	// Respawn in a tab it shares: the same tab, the pane beside it untouched.
	var split struct{ Pane herdrPane }
	if err := (herdrClient{l.socket()}).call(ctx, herdrAct, "pane.split", map[string]any{"target_pane_id": l.pane(ref).PaneID, "pane_id": l.pane(ref).PaneID, "direction": "down", "focus": false}, &split); err != nil {
		t.Fatal(err)
	}
	beside := Ref("herdr:" + l.socket() + ":" + split.Pane.TerminalID)
	if err := b.Rename(ctx, ref, "shared"); !errors.Is(err, ErrSharedWindow) || label() != "renamed" {
		t.Errorf("Rename in a shared tab = %v, label %q; want ErrSharedWindow and the label kept", err, label())
	}
	besideOwner := l.owner(beside)
	was = l.pane(ref)
	cmd, input = typed("two")
	if ref, err = b.Respawn(ctx, ref, cmd); err != nil {
		t.Fatal(err)
	}
	expect(t, "tab after Respawn", l.pane(ref).TabID, was.TabID)
	expect(t, "tab of the pane beside it", l.pane(beside).TabID, was.TabID)
	expect(t, "process of the pane beside it", l.owner(beside), besideOwner)
	if proc.Alive(owner.PID, owner.Start) {
		t.Errorf("the replaced process %d still runs", owner.PID)
	}
	owner = l.owner(ref)
	if b, err = For(ref, owner); err != nil {
		t.Fatal(err)
	}
	await("screen after Respawn", capture, screen)
	if _, err := b.Respawn(ctx, ref, Command{Argv: []string{"/no/such/engine"}, Dir: project}); err == nil {
		t.Error("Respawn with a missing command succeeded")
	}
	if alive, err := b.Alive(ctx, ref); !alive || err != nil {
		t.Errorf("Alive after a Respawn that failed = %v, %v; want true", alive, err)
	}

	slowPane := l.pane(ref).PaneID
	// A server too slow to answer types the prompt once, when it gets to it.
	if err := l.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	err = herdrClient{l.socket()}.call(ctx, 300*time.Millisecond, "pane.send_input", map[string]any{"pane_id": slowPane, "text": "slow", "keys": []string{"Enter"}}, nil)
	if !silent(err) {
		t.Errorf("a prompt to a stopped server = %v; want no answer", err)
	}
	if _, err := Pick("herdr"); err == nil || time.Since(begin) > 5*time.Second {
		t.Errorf("Pick(herdr) of a stopped server = %v after %s; want an error in time", err, time.Since(begin))
	}
	if err := l.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if err := b.Prompt(ctx, ref, "after"); err != nil {
		t.Fatal(err)
	}
	await("prompts of a slow server", input, "\x1b[200~slow\x1b[201~\r\x1b[200~after\x1b[201~\r")

	refusesEveryAct(t, ref, []proc.Process{{PID: os.Getpid()}})

	// A restarted server hands the old pane ids to new shells: the ref is gone, never one of them.
	old := l.pane(ref).PaneID
	l.stop()
	if alive, err := b.Alive(ctx, ref); alive || err != nil {
		t.Errorf("Alive with no server = %v, %v; want false", alive, err)
	}
	if _, err := Pick("herdr"); !errors.Is(err, errHerdrDown) {
		t.Errorf("Pick(herdr) with no server = %v; want not running", err)
	}
	l.start()
	if _, err := (herdrClient{l.socket()}).pane(ctx, old); err != nil {
		t.Errorf("pane %s after the restart: %v; this test no longer meets a reused pane id", old, err)
	}
	for _, o := range []proc.Process{owner, {}} {
		if b, err = For(ref, o); err != nil {
			t.Fatal(err)
		}
		if err := b.Prompt(ctx, ref, "lost"); !errors.Is(err, ErrNoTerminal) {
			t.Errorf("Prompt after a restart, owner %d = %v; want ErrNoTerminal", o.PID, err)
		}
	}

	ref, err = herdrBackend{herdr: herdrClient{l.socket()}}.Spawn(ctx, Command{Argv: []string{"cat"}, Dir: project}, "last", "")
	if err != nil {
		t.Fatal(err)
	}
	owner = l.owner(ref)
	if b, err = For(ref, owner); err != nil {
		t.Fatal(err)
	}
	// A live handoff keeps the process and renames its terminal: the process leads to it.
	before := l.pane(ref).TerminalID
	if err := (herdrClient{l.socket()}).call(ctx, 10*time.Second, "server.live_handoff", nil, nil); err != nil {
		t.Fatal(err)
	}
	l.poll("the new server holds the chat", func() bool { alive, err := b.Alive(ctx, ref); return alive && err == nil })
	if now := here(owner); now == ref || now == "" {
		t.Errorf("the pane found from inside after a handoff = %q; want a new terminal than %s", now, before)
	}
	if err := b.Keys(ctx, ref, []string{"handed over", "Enter"}, false, 0); err != nil {
		t.Fatal(err)
	}
	await("screen after a handoff", func() string { s, _ := b.Capture(ctx, ref, 0); return s }, "handed over\nhanded over")
	if err := b.Close(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if alive, err := b.Alive(ctx, ref); alive || err != nil {
		t.Errorf("Alive after Close = %v, %v; want false", alive, err)
	}
}
