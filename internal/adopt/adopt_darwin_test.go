package adopt

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// macOS withholds the environment of its own programs, which are no engine: a
// script kept in a .claude folder is no chat. Any other program that shows none
// may be one.
func TestScanDoubtsAHiddenEnvironmentButNotOfASystemProgram(t *testing.T) {
	testjail.HostTable(t)
	script := filepath.Join(t.TempDir(), "claude")
	if err := testjail.WriteExecutable(script, []byte("#!/bin/sh\nread x\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name, path string
		args       []string
		doubted    bool
	}{
		{"a system program", "/bin/cat", []string{"claude"}, false},
		{"a script a system shell runs", script, []string{script}, false},
		{"another program", testjail.Unrestricted(t, "/bin/cat"), []string{"claude"}, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			cmd := &exec.Cmd{Path: row.path, Args: row.args, Env: []string{}}
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
			p := proc.Process{PID: cmd.Process.Pid}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				listed, err := proc.Matching(func(args []string) bool { name, _ := adopterOf(args); return name == "claude" })
				if err != nil {
					t.Fatal(err)
				}
				seen := false
				for _, o := range listed {
					seen = seen || o.PID == p.PID && !proc.Forked(o)
				}
				if seen {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("process %d never showed as claude", p.PID)
				}
			}
			unnamed, err := Scan(context.Background(), openTemp(t))
			if err != nil {
				t.Fatalf("Scan error = %v; want none", err)
			}
			var want []string
			if row.doubted {
				want = []string{fmt.Sprintf("claude process %d: its environment cannot be read: read the environment of process %d: the kernel shows none: permission denied", p.PID, p.PID)}
			}
			if own := about(unnamed, "claude", p); fmt.Sprint(own) != fmt.Sprint(want) {
				t.Errorf("doubts = %q; want %q", own, want)
			}
		})
	}
}
