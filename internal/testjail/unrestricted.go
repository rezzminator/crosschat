package testjail

import (
	"embed"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

//go:embed testdata/*.c
var sources embed.FS

// built is where this test run keeps the programs it built; Run sets it.
var built struct {
	sync.Mutex
	dir string
}

// Unrestricted is path as a program whose environment another process may
// read. macOS withholds it for its own programs (/bin/sh, /bin/sleep), and a
// re-signed copy of one is killed on macOS 15, being arm64e: there it is a
// stand-in of that name built from testdata, once a test run; elsewhere path
// itself. The stand-in for /bin/sh knows only what the tests' scripts use.
func Unrestricted(t testing.TB, path string) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return path
	}
	name := filepath.Base(path)
	source, err := sources.ReadFile("testdata/" + name + ".c")
	if err != nil {
		t.Fatalf("no stand-in for %s: %v", path, err)
	}
	built.Lock()
	defer built.Unlock()
	if built.dir == "" {
		t.Fatal("Unrestricted needs a TestMain that calls testjail.Run")
	}
	program := filepath.Join(built.dir, name)
	if _, err := os.Stat(program); err == nil {
		return program
	}
	if err := os.WriteFile(program+".c", source, 0o600); err != nil {
		t.Fatal(err)
	}
	// Built aside, so a failed build leaves nothing under the program's name.
	if said, err := exec.Command("/usr/bin/cc", "-o", program+".new", program+".c").CombinedOutput(); err != nil {
		t.Fatalf("build the stand-in for %s (needs Xcode's command line tools): %v: %s", path, err, said)
	}
	if err := os.Rename(program+".new", program); err != nil {
		t.Fatal(err)
	}
	return program
}
