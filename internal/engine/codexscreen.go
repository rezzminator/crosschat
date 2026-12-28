package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
)

// CodexScreenVerb is the internal entry that runs a Codex screen on an app
// server of its own.
const CodexScreenVerb = "codex-screen"

// Self is the crosschat program a chat's terminal can run, "" when this
// process is not it (a test): a Codex screen then starts without its server.
var Self string

// codexScreenVar holds, in the environment of a screen's own server, the
// screen's command line as JSON: the server's own does not tell what the chat
// was started with.
const codexScreenVar = "CROSSCHAT_CODEX_SCREEN"

// codexThenVar names, to the screen of a wrapper that leads its terminal, the file in which the screen may leave
// the program the terminal goes to after a clean end; with none, the terminal ends with the screen.
const codexThenVar = "CROSSCHAT_SCREEN_THEN"

// codexThen is that program: what to run, its argument list and environment, and the folder it starts in.
type codexThen struct {
	Path string   `json:"path"`
	Argv []string `json:"argv"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
}

// codexLeads and codexBecome are the seams of the handover.
var (
	codexLeads  = func() bool { sid, err := unix.Getsid(0); return err == nil && sid == os.Getpid() }
	codexBecome = syscall.Exec
)

// codexHandover is the file the screen of this wrapper may name a program in, "" when the terminal is not
// the wrapper's own.
func codexHandover() string {
	if !codexLeads() {
		return ""
	}
	state, err := paths.StateDir()
	if err == nil {
		err = os.MkdirAll(filepath.Join(state, "codex"), 0o700)
	}
	if err != nil {
		jsonlog.Error("codex-screen", "the terminal ends with the screen", "error", err.Error())
		return ""
	}
	file := filepath.Join(state, "codex", fmt.Sprintf("then-%d.json", os.Getpid()))
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) { // of an earlier process with this pid
		jsonlog.Error("codex-screen", "the terminal ends with the screen", "error", err.Error())
		return ""
	}
	return file
}

// codexNext reads and removes what the screen left in file; false when it left nothing.
func codexNext(file string) (codexThen, bool) {
	var then codexThen
	if file == "" {
		return then, false
	}
	raw, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return then, false
	}
	if err == nil {
		err = os.Remove(file)
	}
	if err == nil {
		err = json.Unmarshal(raw, &then)
	}
	if err != nil || then.Path == "" {
		jsonlog.Error("codex-screen", "what the screen left after it cannot be run", "file", file, "error", fmt.Sprint(err))
		return then, false
	}
	return then, true
}

// Waits of RunCodexScreen.
const (
	codexServerWait = 10 * time.Second // for the server to answer
	codexEndWait    = 5 * time.Second  // for one half to end after the other
)

// codexSocketMax is the longest path every system's sockaddr_un takes.
const codexSocketMax = 103

// codexRemoteFlags are the screen flags that work beside --remote, which
// refuses, or leaves to the server, the rest (--add-dir, --worktree, --profile
// and more; run live).
var codexRemoteFlags = []string{"-c", "--config", "--enable", "--disable", "--strict-config", "--dangerously-bypass-hook-trust",
	"-C", "--cd", "-m", "--model", "-s", "--sandbox", "-a", "--ask-for-approval", "-i", "--image", "--search", "--no-alt-screen",
	"--approve-for-me", "--dangerously-bypass-approvals-and-sandbox", "--yolo", "--no-daemon", "--last", "--all"}

// codexServerFlags are those of them the server must get as well: what a
// process loads at its start.
var codexServerFlags = []string{"-c", "--config", "--enable", "--disable", "--strict-config", "--dangerously-bypass-hook-trust"}

// codexFlag is the flag a names: "--config" of "--config=x", "-c" of "-cx".
func codexFlag(a string) string {
	if strings.HasPrefix(a, "--") {
		a, _, _ = strings.Cut(a, "=")
		return a
	}
	return a[:2]
}

// codexRemotes reports whether a screen started with args can run on a server
// of its own, and the flags that server takes. `resume` with hook trust bypassed
// cannot: beside --remote it asks for the trust all the same and the chat hangs
// at that dialog, while a new or forked chat does not (run live on 0.180.0).
func codexRemotes(args []string) (server []string, ok bool) {
	command, bypass := "", false
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' {
			if command == "" {
				command = a
			}
			continue
		}
		flag := codexFlag(a)
		bypass = bypass || flag == "--dangerously-bypass-hook-trust"
		if !slices.Contains(codexRemoteFlags, flag) {
			return nil, false
		}
		words := []string{a}
		if n := codexFlags[flag]; a == flag && (n == keep1 || n == drop1) && i+1 < len(args) {
			i++
			words = append(words, args[i])
		}
		if slices.ContainsFunc(words, func(w string) bool { return strings.Contains(w, "writable_roots") }) {
			return nil, false
		}
		if slices.Contains(codexServerFlags, flag) {
			server = append(server, words...)
		}
	}
	if command == "resume" && bypass {
		return nil, false
	}
	return server, true
}

// codexOwned is argv, a screen under --no-daemon, run by crosschat on a server
// of that chat's own: it keeps the hooks and the MCP child in the chat's pane,
// as --no-daemon does, and gives its thread the native route --no-daemon has
// not. argv itself when an argument of it forbids that.
func codexOwned(argv []string) []string {
	if _, ok := codexRemotes(argv[1:]); Self == "" || !ok || !slices.Contains(argv, "--no-daemon") {
		return argv
	}
	return append([]string{Self, CodexScreenVerb, "--"}, argv...)
}

// lastBytes keeps the end of what a process prints.
type lastBytes struct{ bytes.Buffer }

func (l *lastBytes) Write(p []byte) (int, error) {
	n := len(p)
	l.Buffer.Write(p)
	l.Next(l.Len() - min(l.Len(), 2048))
	return n, nil
}

// codexOwn is the server of one screen.
type codexOwn struct {
	process *os.Process
	socket  string
	gone    chan struct{} // closed once it ended
}

func (o *codexOwn) end() {
	_ = o.process.Signal(syscall.SIGTERM) // it may have ended already
	select {
	case <-o.gone:
	case <-time.After(codexEndWait):
		_ = o.process.Kill()
		<-o.gone
	}
	if err := os.Remove(o.socket); err != nil && !os.IsNotExist(err) {
		jsonlog.Error("codex-screen", "socket left behind", "error", err.Error())
	}
}

// RunCodexScreen runs argv, a Codex screen under --no-daemon, in this terminal
// on an app server of its own, both ending with either, and returns the
// screen's exit code. With no server to be had it runs argv as it is.
func RunCodexScreen(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	runtime.LockOSThread() // Linux ends the server with the thread that started it (codexServerAttr)
	defer runtime.UnlockOSThread()
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(signals)
	reapCodexOrphans()
	args := slices.Clone(argv[1:])
	var gone chan struct{} // nil, so never ready, with no server
	server, err := codexServe(ctx, argv)
	if err != nil {
		jsonlog.Error("codex-screen", "no server of its own: the chat runs under --no-daemon", "error", err.Error())
	} else {
		defer server.end()
		gone = server.gone
		at := slices.Index(args, "--no-daemon")
		args = slices.Replace(args, at, at+1, "--remote", "unix://"+server.socket)
	}
	screen := exec.Command(argv[0], args...)
	screen.Stdin, screen.Stdout, screen.Stderr = stdin, stdout, stderr
	screen.SysProcAttr = codexScreenAttr()
	then := codexHandover()
	screen.Env = append(os.Environ(), codexThenVar+"="+then)
	if err := screen.Start(); err != nil {
		return 1, fmt.Errorf("start %s: %w", argv[0], err)
	}
	ended := make(chan struct{})
	go func() {
		_ = screen.Wait() // its state is read below
		close(ended)
	}()
	var kill <-chan time.Time
	stopped := false
	stop := func(sig os.Signal) {
		stopped = true
		_ = screen.Process.Signal(sig)
		if kill == nil {
			kill = time.After(codexEndWait)
		}
	}
	for {
		select {
		case <-ended:
			code := screen.ProcessState.ExitCode()
			if code < 0 {
				return 1, nil // ended by a signal
			}
			// A stop of the chat hands nothing over, one that is only now arriving either.
			if next, ok := codexNext(then); ok && code == 0 && !stopped && len(signals) == 0 {
				if server != nil {
					server.end() // exec runs no defer
				}
				signal.Stop(signals)
				if next.Dir != "" {
					if err := os.Chdir(next.Dir); err != nil {
						jsonlog.Error("codex-screen", "the next program starts in this folder", "error", err.Error())
					}
				}
				if err := codexBecome(next.Path, next.Argv, next.Env); err != nil {
					return 1, fmt.Errorf("start %s after the screen: %w", next.Path, err)
				}
			}
			return code, nil
		case sig := <-signals:
			if sig == syscall.SIGHUP || sig == syscall.SIGTERM { // the terminal sends the others to the screen itself
				stop(sig)
			}
		case <-gone: // a stop of the chat ends its server
			gone = nil
			jsonlog.Error("codex-screen", "the chat's server ended: stopping its screen")
			stop(syscall.SIGTERM)
		case <-kill:
			_ = screen.Process.Kill()
		}
	}
}

// codexOrphans are the screen servers among procs whose wrapper is gone and
// whose screen none of procs is.
func codexOrphans(procs []proc.Process, orphan func(pid int) bool) []proc.Process {
	var left []proc.Process
	for _, p := range procs {
		if !codexOwnServer(p.Args) || !orphan(p.PID) {
			continue
		}
		remote := "unix://" + codexListen(p.Args)
		if !slices.ContainsFunc(procs, func(s proc.Process) bool {
			at := slices.Index(s.Args, "--remote")
			return at >= 0 && at+1 < len(s.Args) && s.Args[at+1] == remote
		}) {
			left = append(left, p)
		}
	}
	return left
}

// reapCodexOrphans ends the servers of this state folder that a killed wrapper
// left: macOS ends no child with its parent.
func reapCodexOrphans() {
	state, err := paths.StateDir()
	if err != nil {
		jsonlog.Error("codex-screen", "no look for servers left behind", "error", err.Error())
		return
	}
	procs, err := proc.Matching(func(args []string) bool {
		return slices.Contains(args, "app-server") || slices.Contains(args, "--remote")
	})
	if err != nil {
		jsonlog.Error("codex-screen", "no look for servers left behind", "error", err.Error())
		return
	}
	for _, p := range codexOrphans(procs, func(pid int) bool {
		up, err := proc.Ancestors(pid)
		return err == nil && len(up) == 0
	}) {
		socket := codexListen(p.Args)
		if filepath.Dir(socket) != filepath.Join(state, "codex") {
			continue
		}
		if err := proc.Signal(p.PID, p.Start, syscall.SIGTERM); err != nil {
			jsonlog.Error("codex-screen", "a server left behind goes on", "error", err.Error())
			continue
		}
		if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
			jsonlog.Error("codex-screen", "socket left behind", "error", err.Error())
		}
	}
}

// codexServe starts the server of the screen argv and waits until it answers.
func codexServe(ctx context.Context, argv []string) (*codexOwn, error) {
	flags, ok := codexRemotes(argv[1:])
	if !ok || !slices.Contains(argv, "--no-daemon") {
		return nil, fmt.Errorf("its arguments fit no server: %q", argv)
	}
	state, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(state, "codex")
	socket := filepath.Join(dir, fmt.Sprintf("%s%d.sock", codexOwnPrefix, os.Getpid()))
	if len(socket) > codexSocketMax {
		return nil, fmt.Errorf("%s is too long for a socket", socket)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) { // of an earlier process with this pid
		return nil, err
	}
	screen, err := json.Marshal(argv[1:])
	if err != nil {
		return nil, err
	}
	said := new(lastBytes)
	cmd := exec.Command(argv[0], append(flags, "app-server", "--listen", "unix://"+socket)...)
	cmd.Env = append(os.Environ(), codexScreenVar+"="+string(screen))
	cmd.Stderr = said
	cmd.WaitDelay = time.Second // a child of the server may hold its stderr
	cmd.SysProcAttr = codexServerAttr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	own := &codexOwn{cmd.Process, socket, make(chan struct{})}
	go func() {
		_ = cmd.Wait() // what it said tells more than its state
		close(own.gone)
	}()
	deadline := time.After(codexServerWait)
	for {
		s, err := codexDial(ctx, socket)
		if err == nil {
			s.close()
			return own, nil
		}
		select {
		case <-own.gone:
			return nil, fmt.Errorf("its server ended: %s", strings.TrimSpace(said.String()))
		case <-ctx.Done():
			own.end()
			return nil, ctx.Err()
		case <-deadline:
			own.end()
			return nil, fmt.Errorf("its server did not answer in %s: %w", codexServerWait, err)
		case <-time.After(30 * time.Millisecond):
		}
	}
}
