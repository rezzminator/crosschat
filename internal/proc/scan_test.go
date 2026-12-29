package proc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMatchingDropsAProcessThatStopsFittingWhileRead(t *testing.T) {
	sleeper := exec.Command("sleep", "30.0417")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	var asked atomic.Int32
	found, err := Matching(func(args []string) bool { return slices.Contains(args, "30.0417") && asked.Add(1) == 1 })
	if err != nil || len(found) != 0 || asked.Load() != 2 {
		t.Fatalf("Matching = %d processes, %v, fitting %d times; want none once it stops fitting, asked twice", len(found), err, asked.Load())
	}
}

// A process start is read only for a process whose arguments keep takes.
func TestMatchingReadsTheStartOfAKeptProcessAlone(t *testing.T) {
	sleeper := exec.Command("sleep", "30.0418")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	defer func(f func(int) (string, error)) { startOf = f }(startOf)
	var read, others atomic.Int32
	startOf = func(pid int) (string, error) {
		read.Add(1)
		if pid != sleeper.Process.Pid {
			others.Add(1)
		}
		return Start(pid)
	}
	found, err := Matching(func(args []string) bool { return slices.Contains(args, "30.0418") })
	if err != nil || len(found) != 1 || read.Load() != 1 || others.Load() != 0 {
		t.Fatalf("Matching = %d processes, %v, %d starts read, %d of them of other processes; want 1, nil, 1, 0", len(found), err, read.Load(), others.Load())
	}
}

func TestListNamesAProcessWithItsArgumentsEnvironmentFolderAndFiles(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Create(filepath.Join(dir, "held.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	also := func(name string, flag int) *os.File {
		f, err := os.OpenFile(filepath.Join(dir, name), flag|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	appended, read := also("appended.jsonl", os.O_WRONLY|os.O_APPEND), also("read.jsonl", os.O_RDONLY)
	// PWD is stale: the folder is what the kernel says, never that variable.
	child := &exec.Cmd{Path: testjail.Unrestricted(t, "/bin/sleep"), Args: []string{"sleep", "30"}}
	child.Dir, child.Env, child.ExtraFiles = dir, []string{"MARK=a=b", "EMPTY=", "PWD=/invented/elsewhere"}, []*os.File{held, appended, read}
	before := time.Now()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	all, err := List()
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(all, func(p Process) bool { return p.PID == pid })
	if at < 0 {
		t.Fatalf("List() has no process %d among %d", pid, len(all))
	}
	if got := all[at].Args; !slices.Equal(got, []string{"sleep", "30"}) {
		t.Errorf("Args = %q; want sleep 30", got)
	}
	if began, err := StartedAt(all[at].Start); err != nil || began.Sub(before).Abs() > 3*time.Second {
		t.Errorf("StartedAt(%q) = %s, %v; want about %s", all[at].Start, began, err, before)
	}
	wanted := func(args []string) bool { return slices.Equal(args, []string{"sleep", "30"}) }
	some, err := Matching(wanted)
	if err != nil || !slices.ContainsFunc(some, func(p Process) bool { return p.PID == pid && p.Start == all[at].Start }) || slices.ContainsFunc(some, func(p Process) bool { return !wanted(p.Args) }) {
		t.Errorf("Matching(sleep 30) has %d processes, %v; want %d among them and no other command", len(some), err, pid)
	}
	env, err := Env(pid)
	if err != nil || env["MARK"] != "a=b" || len(env) != 3 {
		t.Errorf("Env = %q, %v; want MARK=a=b, EMPTY and PWD", env, err)
	}
	if got, err := Dir(pid); err != nil || got != dir {
		t.Errorf("Dir = %q, %v; want %q", got, err, dir)
	}
	files, err := WrittenFiles(pid)
	if runtime.GOOS == "linux" && (err != nil || !slices.Contains(files, held.Name()) || !slices.Contains(files, appended.Name()) || slices.Contains(files, read.Name())) {
		t.Errorf("WrittenFiles = %q, %v; want %s and %s, not %s", files, err, held.Name(), appended.Name(), read.Name())
	}
	if runtime.GOOS == "darwin" && !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("WrittenFiles error = %v; want ErrUnsupported", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait() // killed: its exit status says nothing
	if all, err := List(); err != nil || slices.ContainsFunc(all, func(p Process) bool { return p.PID == pid }) {
		t.Errorf("List() after the kill still names %d (%v)", pid, err)
	}
	if _, err := Env(pid); !errors.Is(err, ErrNoProcess) {
		t.Errorf("Env of an ended process = %v; want ErrNoProcess", err)
	}
	if got, err := Dir(pid); got != "" || err == nil {
		t.Errorf("Dir of an ended process = %q, %v; want an error and no folder", got, err)
	}
	if _, err := StartedAt("no time"); err == nil {
		t.Error("StartedAt(no time) = nil error")
	}
}
