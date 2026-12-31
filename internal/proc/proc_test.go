package proc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestAliveFollowsTheProcessAndItsStart(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	start, err := Start(pid)
	if err != nil || start == "" {
		t.Fatalf("Start(%d) = %q, %v; want a start time", pid, start, err)
	}
	again, err := Start(pid)
	if err != nil || again != start {
		t.Fatalf("Start(%d) again = %q, %v; want %q", pid, again, err, start)
	}
	for _, row := range []struct {
		name  string
		start string
		want  bool
	}{
		{"recorded start", start, true},
		{"unrecorded start", "", true},
		{"another start (a reused pid)", start + "1", false},
	} {
		if got := Alive(pid, row.start); got != row.want {
			t.Errorf("%s: Alive(%d, %q) = %v; want %v", row.name, pid, row.start, got, row.want)
		}
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("killed child exited cleanly")
	}
	deadline := time.Now().Add(5 * time.Second)
	for Alive(pid, start) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if Alive(pid, start) {
		t.Fatalf("Alive(%d, %q) after kill = true; want false", pid, start)
	}
	if _, err := Start(pid); err != ErrNoProcess {
		t.Fatalf("Start(%d) after kill error = %v; want ErrNoProcess", pid, err)
	}
	if Alive(0, "") {
		t.Fatal("Alive(0) = true; want false")
	}
}

func TestAncestorsBeginAtTheParent(t *testing.T) {
	chain, err := Ancestors(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) == 0 || chain[0].PID != os.Getppid() {
		t.Fatalf("Ancestors(self) = %+v; want the parent %d first", chain, os.Getppid())
	}
	start, err := Start(os.Getppid())
	if err != nil || chain[0].Start != start || len(chain[0].Args) == 0 {
		t.Fatalf("parent = %+v; want start %q and its arguments (%v)", chain[0], start, err)
	}
}

// A shell's subshell runs under its parent's own command line; a command it
// starts does not.
func TestForkedIsACopyOfItsParent(t *testing.T) {
	shell := exec.Command("sh", "-c", "(read _; :) <&3 & sleep 30 & echo $!; echo ready; wait")
	hold, release, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	defer hold.Close()
	shell.ExtraFiles = []*os.File{hold}
	out, err := shell.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	var sleeper int
	if _, err := fmt.Fscan(out, &sleeper); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if start, err := Start(sleeper); err == nil {
			_ = Signal(sleeper, start, syscall.SIGKILL)
		}
		_ = shell.Process.Kill()
		_ = shell.Wait()
	})
	forked := func() map[bool]int {
		all, err := List()
		if err != nil {
			t.Fatal(err)
		}
		got := map[bool]int{}
		for _, p := range all {
			if info, err := read(p.PID); err == nil && info.ppid == shell.Process.Pid {
				got[Forked(p)]++
			}
		}
		return got
	}
	// The sleeper is a copy too until it has become its command.
	deadline := time.Now().Add(10 * time.Second)
	got := forked()
	for (got[true] != 1 || got[false] != 1) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		got = forked()
	}
	if got[true] != 1 || got[false] != 1 {
		t.Fatalf("children of the shell by Forked = %v; want one subshell and one command", got)
	}
}

// A scan reads processes that end under it: one on its way out is gone, never a
// failed read.
func TestEnvOfAProcessOnItsWayOutNeverFails(t *testing.T) {
	path := testjail.Unrestricted(t, "/usr/bin/true")
	reads := 0
	for range 400 {
		child := exec.Command(path)
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			_, err := Env(child.Process.Pid)
			if errors.Is(err, ErrNoProcess) {
				break
			}
			if err != nil {
				_ = child.Wait()
				t.Fatalf("Env of a process on its way out, after %d reads: %v", reads, err)
			}
			reads++
			if !Alive(child.Process.Pid, "") {
				break
			}
		}
		if err := child.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if reads == 0 {
		t.Fatal("no process was read while it ran")
	}
}

func TestTTYIsTheTerminalOfTheProcess(t *testing.T) {
	const say = `echo "$(tty) $$"; exec cat`
	args := []string{"-q", "/dev/null", "/bin/sh", "-c", say}
	if runtime.GOOS == "linux" {
		args = []string{"-qc", say, "/dev/null"}
	}
	cmd := exec.Command("/usr/bin/script", args...) // gives the shell a terminal of its own
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	defer time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() }).Stop() // a silent script ends the read
	var want string
	var pid int
	if _, err := fmt.Fscan(out, &want, &pid); err != nil {
		t.Fatal(err)
	}
	if got, err := TTY(pid); err != nil || "/dev/"+got != want {
		t.Errorf("TTY(%d) = %q, %v; want %s", pid, got, err, want)
	}
	if got, err := TTY(1); err == nil && got != "" {
		t.Errorf("TTY of the first process = %q; want none", got)
	}
	if _, err := TTY(1 << 30); !errors.Is(err, ErrNoProcess) {
		t.Errorf("TTY of no process = %v; want ErrNoProcess", err)
	}
}

func TestDirOfNoProcess(t *testing.T) {
	if _, err := Dir(1 << 30); !errors.Is(err, ErrNoProcess) {
		t.Errorf("Dir of no process = %v; want ErrNoProcess", err)
	}
}
