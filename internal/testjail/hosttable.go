package testjail

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// HostTable gives t the host's process table to itself until it ends, against
// the other packages' tests run beside it: one test starts a claude nobody may
// look into, another holds that no such process runs.
func HostTable(t *testing.T) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "crosschat-test-hosttable-"+strconv.Itoa(os.Getuid())), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() }) // the lock goes with it
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
}
