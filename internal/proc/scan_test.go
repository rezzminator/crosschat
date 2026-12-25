package proc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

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
	child := exec.Command("sleep", "30")
	child.Dir, child.Env, child.ExtraFiles = dir, []string{"MARK=a=b", "EMPTY=", "PWD=" + dir}, []*os.File{held}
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
	env, err := Env(pid)
	if err != nil || env["MARK"] != "a=b" || len(env) != 3 {
		t.Errorf("Env = %q, %v; want MARK=a=b, EMPTY and PWD", env, err)
	}
	if got, err := Dir(pid); err != nil || got != dir {
		t.Errorf("Dir = %q, %v; want %q", got, err, dir)
	}
	files, err := OpenFiles(pid)
	if runtime.GOOS == "linux" && (err != nil || !slices.Contains(files, held.Name())) {
		t.Errorf("OpenFiles = %q, %v; want %s among them", files, err, held.Name())
	}
	if runtime.GOOS == "darwin" && !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("OpenFiles error = %v; want ErrUnsupported", err)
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
	if _, err := StartedAt("no time"); err == nil {
		t.Error("StartedAt(no time) = nil error")
	}
}
