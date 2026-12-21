package proc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExecutableOfThisProcessIsTheTestBinary(t *testing.T) {
	want, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, _ = filepath.EvalSymlinks(want)
	got, err := Executable(os.Getpid())
	if got, _ = filepath.EvalSymlinks(got); err != nil || got != want {
		t.Fatalf("Executable(self) = %q, %v; want %q", got, err, want)
	}
	if got, err := Executable(1 << 30); err == nil {
		t.Fatalf("Executable(no such pid) = %q, nil; want an error", got)
	}
}
