package proc

import (
	"errors"
	"io/fs"
	"maps"
	"os/exec"
	"testing"
)

// macOS answers for its own programs with no environment, which is a refusal to
// show it, never a process that has none. With System Integrity Protection off
// it shows theirs as any other.
func TestEnvOfASystemProgramIsRefusedNotEmpty(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	child.Env = []string{"MARK=here"}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	env, err := Env(child.Process.Pid)
	shown := err == nil && maps.Equal(env, map[string]string{"MARK": "here"})
	refused := errors.Is(err, fs.ErrPermission) && !errors.Is(err, ErrNoProcess)
	if !shown && !refused {
		t.Fatalf("Env of /bin/sleep = %d variables, %v; want MARK=here alone or a permission error", len(env), err)
	}
}

// The kernel's own strings follow the environment, with no empty string between
// them when the two happen to end on a word boundary.
func TestEnvEndsWhereTheKernelsStringsBegin(t *testing.T) {
	defer func(f func(int) ([]byte, error)) { argArea = f }(argArea)
	const head = "\x02\x00\x00\x00/bin/sleep\x00\x00\x00\x00\x00\x00sleep\x0030\x00"
	const kernel = "ptr_munge=\x00\x00\x00main_stack=\x00\x00executable_file=0x1,0x2\x00"
	for _, row := range []struct {
		name, area string
		want       map[string]string
		refused    bool
	}{
		{"an empty string between", head + "MARK=here\x00EMPTY=\x00\x00\x00" + kernel, map[string]string{"MARK": "here", "EMPTY": ""}, false},
		{"none between", head + "MARK=here\x00stack_guard=0x1\x00malloc_entropy=0x1,0x2\x00" + kernel, map[string]string{"MARK": "here"}, false},
		{"none between, the guard page first", head + "MARK=here\x00pfz=0x1\x00stack_guard=0x1\x00" + kernel, map[string]string{"MARK": "here"}, false},
		{"none between, the pointer key first", head + "MARK=here\x00" + kernel, map[string]string{"MARK": "here"}, false},
		{"user variables of the kernel's names", head + "main_stack=big\x00pfz=1\x00MARK=here\x00" + kernel, map[string]string{"main_stack": "big", "pfz": "1", "MARK": "here"}, false},
		{"withheld", head, nil, true},
		{"the kernel's strings alone", head + "stack_guard=0x1\x00" + kernel, nil, true},
		{"malformed", "\x02\x00", nil, false},
	} {
		argArea = func(int) ([]byte, error) { return []byte(row.area), nil }
		env, err := Env(1)
		if !maps.Equal(env, row.want) || errors.Is(err, fs.ErrPermission) != row.refused || (err == nil) != (row.want != nil) || errors.Is(err, ErrNoProcess) {
			t.Errorf("%s: Env = %q, %v; want %q, refused %v", row.name, env, err, row.want, row.refused)
		}
	}
}
