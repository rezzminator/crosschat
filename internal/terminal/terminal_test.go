package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

var serverSeq atomic.Int64

// server starts a private tmux server's name for this test and kills the server on exit.
func server(t *testing.T) []string {
	t.Helper()
	if _, err := Pick("tmux"); err != nil {
		t.Fatalf("tmux is required: %v", err)
	}
	name := fmt.Sprintf("cc-test-%d-%d", os.Getpid(), serverSeq.Add(1))
	t.Setenv("CROSSCHAT_TMUX_SOCKET", name)
	t.Cleanup(func() { run(context.Background(), []string{"-L", name}, "kill-server") })
	return []string{"-L", name}
}

func spawn(t *testing.T, argv []string, space string) Ref {
	t.Helper()
	ref, err := tmuxBackend{}.Spawn(context.Background(), Command{Argv: argv}, "chat", space)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// waitFor polls the pane until its captured text equals want, bounded.
func waitFor(t *testing.T, ref Ref, tail int, want string) {
	t.Helper()
	var got string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if got, err = (tmuxBackend{}).Capture(context.Background(), ref, tail); err == nil && got == want {
			return
		}
	}
	t.Fatalf("capture of %s (tail %d) = %q; want %q", ref, tail, got, want)
}

func sessionOf(t *testing.T, srv []string, ref Ref) string {
	t.Helper()
	_, pane, _ := splitRef(ref)
	out, err := run(context.Background(), srv, "display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSpawnKeysCaptureRespawnPlaceCloseOnPrivateServer(t *testing.T) {
	srv := server(t)
	ctx := context.Background()
	b := tmuxBackend{}
	ref := spawn(t, []string{"cat"}, "")
	if !strings.HasPrefix(string(ref), "tmux:") || !strings.Contains(string(ref), ":%") {
		t.Fatalf("Ref = %q; want tmux:SOCKET:%%N", ref)
	}
	if got := sessionOf(t, srv, ref); got != "crosschat" {
		t.Fatalf("default space session = %q; want crosschat", got)
	}
	if !b.Alive(ctx, ref) {
		t.Fatal("Alive of a running pane = false")
	}

	if err := b.Keys(ctx, ref, []string{"hello world"}, true, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.Keys(ctx, ref, []string{"Enter", "X", "Enter"}, false, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ref, 0, "hello world\nhello world\nX\nX")
	waitFor(t, ref, 2, "X\nX")

	// Respawn replaces the process in the same pane.
	if err := b.Respawn(ctx, ref, Command{Argv: []string{"sh", "-c", "echo $CC_VAR; pwd; exec cat"}, Env: map[string]string{"CC_VAR": "set-by-respawn"}, Dir: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ref, 0, "set-by-respawn\n/tmp")

	// Place moves the window to another session, creating it, and leaves no placeholder behind.
	if err := b.Place(ctx, ref, "work"); err != nil {
		t.Fatal(err)
	}
	if got := sessionOf(t, srv, ref); got != "work" {
		t.Fatalf("session after Place = %q; want work", got)
	}
	windows, err := run(ctx, srv, "list-windows", "-a", "-F", "#{session_name}:#{window_name}")
	if err != nil || windows != "work:chat" {
		t.Fatalf("windows after Place = %q, %v; want only work:chat", windows, err)
	}
	if err := b.Place(ctx, ref, ""); err != nil {
		t.Fatal(err)
	}
	if got := sessionOf(t, srv, ref); got != "crosschat" {
		t.Fatalf("session after Place into the default space = %q; want crosschat", got)
	}

	if err := b.Close(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if b.Alive(ctx, ref) {
		t.Fatal("Alive after Close = true")
	}
}

func TestSpawnPassesEnvDirAndArgvAndJoinsAnExistingSpace(t *testing.T) {
	srv := server(t)
	first := spawn(t, []string{"cat"}, "team")
	second, err := tmuxBackend{}.Spawn(context.Background(), Command{
		Argv: []string{"sh", "-c", "echo \"$A-$B\"; pwd; exec cat"},
		Env:  map[string]string{"A": "one", "B": "two words"},
		Dir:  "/tmp",
	}, "second", "team")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, second, 0, "one-two words\n/tmp")
	if a, b := sessionOf(t, srv, first), sessionOf(t, srv, second); a != "team" || b != "team" {
		t.Fatalf("sessions = %q, %q; want both team", a, b)
	}
	names, err := run(context.Background(), srv, "list-windows", "-t", "=team", "-F", "#{window_name}")
	if err != nil || names != "chat\nsecond" {
		t.Fatalf("windows of team = %q, %v; want chat and second", names, err)
	}
	if _, err := (tmuxBackend{}).Spawn(context.Background(), Command{}, "x", ""); err == nil {
		t.Fatal("Spawn of an empty command succeeded")
	}
}

func TestAliveIsFalseForAnExitedProcessAndAForeignOrMissingPane(t *testing.T) {
	srv := server(t)
	ctx := context.Background()
	keep := spawn(t, []string{"cat"}, "")
	ref := spawn(t, []string{"cat"}, "")
	_, pane, _ := splitRef(ref)
	if _, err := run(ctx, srv, "set-option", "-p", "-t", pane, "remain-on-exit", "on"); err != nil {
		t.Fatal(err)
	}
	if err := (tmuxBackend{}).Keys(ctx, ref, []string{"C-d"}, false, 0); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name string
		ref  Ref
		want bool
	}{
		{"running pane", keep, true},
		{"exited pane kept by remain-on-exit", ref, false},
		{"no such pane", Ref(strings.Replace(string(keep), ":%", ":%99", 1)), false},
		{"server that is not running", "tmux:/tmp/crosschat-no-such-socket:%0", false},
		{"unknown terminal", "", false},
	} {
		var got bool
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got = (tmuxBackend{}).Alive(ctx, row.ref); got == row.want {
				break
			}
		}
		if got != row.want {
			t.Errorf("%s: Alive = %v; want %v", row.name, got, row.want)
		}
	}
}

func TestShowSwitchesOnTheSameServerAndReturnsAttachElsewhere(t *testing.T) {
	srv := server(t)
	ctx := context.Background()
	b := tmuxBackend{}
	caller := spawn(t, []string{"cat"}, "a")
	target := spawn(t, []string{"cat"}, "b")
	socket, pane, _ := splitRef(target)

	attach, err := b.Show(ctx, target, Ref("tmux:/some/other/socket:%1"))
	want := []string{"tmux", "-S", socket, "attach", "-t", pane}
	if err != nil || strings.Join(attach, " ") != strings.Join(want, " ") {
		t.Fatalf("Show from another server = %v, %v; want %v", attach, err, want)
	}
	if attach, err = b.Show(ctx, target, ""); err != nil || len(attach) != len(want) {
		t.Fatalf("Show with no caller = %v, %v; want the attach argv", attach, err)
	}
	// The window the pane sits in is the one selected in its session.
	out, err := run(ctx, srv, "display-message", "-p", "-t", pane, "#{window_active}")
	if err != nil || out != "1" {
		t.Fatalf("target window active = %q, %v; want 1", out, err)
	}
	// Same server, no client attached to the caller's session: Show reports it.
	if attach, err = b.Show(ctx, target, caller); attach != nil || err == nil || !strings.Contains(err.Error(), "no tmux client is attached") {
		t.Fatalf("Show on the same server with no client = %v, %v; want nil and the no-client error", attach, err)
	}
	// With a client attached to the caller's session, Show switches it to the target's session.
	attachClient(t, srv, "a")
	if attach, err = b.Show(ctx, target, caller); attach != nil || err != nil {
		t.Fatalf("Show on the same server = %v, %v; want nil, nil", attach, err)
	}
	var shown string
	for deadline := time.Now().Add(5 * time.Second); shown != "b" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		shown, _ = run(ctx, srv, "list-clients", "-F", "#{session_name}")
	}
	if shown != "b" {
		t.Fatalf("session shown by the client after Show = %q; want b", shown)
	}
}

// attachClient attaches a client to session on a pseudo-terminal, which ends with the test's server.
func attachClient(t *testing.T, srv []string, session string) {
	t.Helper()
	const pty = "import os, pty, sys\npid, fd = pty.fork()\nif pid == 0:\n    os.execvp(sys.argv[1], sys.argv[1:])\nos.waitpid(pid, 0)\n"
	args := append(append([]string{"-c", pty, tmuxBin}, srv...), "attach", "-t", session)
	cmd := exec.Command("python3", args...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("python3 is required to attach a client: %v", err)
	}
	t.Cleanup(func() { run(context.Background(), srv, "kill-server"); cmd.Wait() })
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if out, _ := run(context.Background(), srv, "list-clients", "-t", session, "-F", "#{client_name}"); out != "" {
			return
		}
	}
	t.Fatalf("no client attached to session %s", session)
}

func TestCaptureRefusesANegativeTail(t *testing.T) {
	server(t)
	ref := spawn(t, []string{"cat"}, "")
	if _, err := (tmuxBackend{}).Capture(context.Background(), ref, -1); err == nil {
		t.Fatal("Capture with tail -1 succeeded")
	}
}

func TestForPickAndHere(t *testing.T) {
	for _, row := range []struct {
		ref  Ref
		want bool
	}{
		{"tmux:/tmp/tmux-1/default:%3", true},
		{"tmux:/tmp/a:b/c:%12", true},
		{"", false},
		{"tmux:", false},
		{"tmux:/tmp/x", false},
		{"tmux:/tmp/x:3", false},
		{"herdr:1:2", false},
	} {
		b, err := For(row.ref)
		if row.want && (err != nil || b == nil || b.Name() != "tmux") {
			t.Errorf("For(%q) = %v, %v; want the tmux backend", row.ref, b, err)
		}
		if !row.want && (b != nil || !errors.Is(err, ErrNoTerminal)) {
			t.Errorf("For(%q) = %v, %v; want ErrNoTerminal", row.ref, b, err)
		}
	}

	for _, name := range []string{"tmux", "auto"} {
		if b, err := Pick(name); err != nil || b == nil || b.Name() != "tmux" {
			t.Errorf("Pick(%q) = %v, %v; want the tmux backend", name, b, err)
		}
	}
	if b, err := Pick("none"); b != nil || err != nil {
		t.Errorf("Pick(none) = %v, %v; want nil, nil", b, err)
	}
	if b, err := Pick("herdr"); b != nil || err == nil {
		t.Errorf("Pick(herdr) = %v, %v; want an error", b, err)
	}
	t.Setenv("PATH", t.TempDir())
	if b, err := Pick("auto"); b != nil || err != nil {
		t.Errorf("Pick(auto) without tmux on PATH = %v, %v; want nil, nil", b, err)
	}
	if b, err := Pick("tmux"); b != nil || err == nil {
		t.Errorf("Pick(tmux) without tmux on PATH = %v, %v; want an error", b, err)
	}

	for _, row := range []struct {
		name string
		env  map[string]string
		want Ref
	}{
		{"inside tmux", map[string]string{"TMUX": "/tmp/tmux-1/default,4242,0", "TMUX_PANE": "%7"}, "tmux:/tmp/tmux-1/default:%7"},
		{"socket path with a comma", map[string]string{"TMUX": "/tmp/a,b/sock,4242,0", "TMUX_PANE": "%1"}, "tmux:/tmp/a,b/sock:%1"},
		{"no tmux", map[string]string{}, ""},
		{"no pane", map[string]string{"TMUX": "/tmp/s,1,0"}, ""},
		{"no TMUX", map[string]string{"TMUX_PANE": "%1"}, ""},
		{"malformed TMUX", map[string]string{"TMUX": "/tmp/s", "TMUX_PANE": "%1"}, ""},
	} {
		if got := Here(func(k string) string { return row.env[k] }); got != row.want {
			t.Errorf("Here(%s) = %q; want %q", row.name, got, row.want)
		}
	}
}
