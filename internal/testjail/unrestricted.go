package testjail

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// Unrestricted is path as a program whose environment another process may
// read. macOS withholds it for its own programs (/bin/sh, /bin/sleep), so
// there it is a re-signed copy; elsewhere path itself. /bin/sh there only
// execs another shell, so the copy is of /bin/dash.
func Unrestricted(t testing.TB, path string) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return path
	}
	if path == "/bin/sh" {
		path = "/bin/dash"
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), filepath.Base(path))
	if err := WriteExecutable(copied, body, 0o755); err != nil {
		t.Fatal(err)
	}
	if said, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", copied).CombinedOutput(); err != nil {
		t.Fatalf("sign the copy of %s: %v: %s", path, err, said)
	}
	return copied
}
