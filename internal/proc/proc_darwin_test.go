package proc

import (
	"errors"
	"io/fs"
	"os/exec"
	"testing"
)

// macOS answers for its own programs with no environment, which is a refusal to
// show it, never a process that has none.
func TestEnvOfASystemProgramIsRefusedNotEmpty(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	child.Env = []string{"MARK=here"}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	env, err := Env(child.Process.Pid)
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrNoProcess) {
		t.Fatalf("Env of /bin/sleep = %d variables, %v; want a permission error", len(env), err)
	}
}
