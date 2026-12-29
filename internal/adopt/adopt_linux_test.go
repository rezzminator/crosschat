package adopt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestScanNamesAProcessWhoseEnvironmentItMayNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	testjail.HostTable(t)
	// The kernel hides the environment of a program its user may not read.
	raw, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(t.TempDir(), "sh")
	if err := os.WriteFile(shell, raw, 0o100); err != nil {
		t.Fatal(err)
	}
	p := shellProcess(t, shell, nil, "claude")
	if _, err := proc.Env(p.PID); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Env(%d) = %v; want permission denied (not as root)", p.PID, err)
	}
	unnamed, err := Scan(context.Background(), openTemp(t))
	if err != nil {
		t.Fatalf("Scan error = %v; want none", err)
	}
	want := fmt.Sprintf("claude process %d: its environment cannot be read: read the environment of process %d: open /proc/%d/environ: permission denied", p.PID, p.PID, p.PID)
	if own := about(unnamed, "claude", p); len(own) != 1 || own[0] != want {
		t.Errorf("unnamed = %v; want %q", unnamed, want)
	}
}
