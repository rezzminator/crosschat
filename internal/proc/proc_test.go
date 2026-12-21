package proc

import (
	"os"
	"os/exec"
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
