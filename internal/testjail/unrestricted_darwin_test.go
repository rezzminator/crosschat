package testjail

import (
	"debug/macho"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) { os.Exit(Run(m)) }

// macOS 15 kills an arm64e program (subtype 2) Apple did not sign, and where a
// newer one runs it a test cannot tell.
func TestUnrestrictedIsAProgramEveryMacOSRuns(t *testing.T) {
	sources, err := filepath.Glob("testdata/*.c")
	if err != nil || len(sources) == 0 {
		t.Fatalf("sources = %q, %v; want some", sources, err)
	}
	for _, source := range sources {
		name := strings.TrimSuffix(filepath.Base(source), ".c")
		program, err := macho.Open(Unrestricted(t, "/bin/"+name))
		if err != nil {
			t.Errorf("%s: %v; want a program of one architecture", name, err)
			continue
		}
		if program.Cpu == macho.CpuArm64 && program.SubCpu&0xffffff != 0 {
			t.Errorf("%s: arm64 subtype %#x; want plain arm64", name, program.SubCpu)
		}
		program.Close()
	}
}

// What the scripts of the other packages rely on, and that a script past it
// fails instead of doing something else.
func TestUnrestrictedShellRunsWhatTheTestsWriteAndNoMore(t *testing.T) {
	sh := Unrestricted(t, "/bin/sh")
	for _, row := range []struct {
		script string
		code   int
	}{
		{"read x; read x; :", 0},
		{"read x; read x", 1}, // one line on stdin, then its end
		{"cd /invented && cat; cat < /invented", 1},
		{"cd / && '" + sh + "' -c 'read x' --no-daemon; :", 0},
		{"sleep 600 & kill $!; :", 0},
		{"exec 3<&0; (read y <&3) & read x; :", 0},
		{"echo a | cat", 97},
		{"echo $HOME", 97},
		{": && : &", 97},
		{"read x; ; read x", 97},
		{"read 'x", 97},
		{"", 0},
	} {
		cmd := exec.Command(sh, "-c", row.script)
		cmd.Stdin = strings.NewReader("one\n")
		said, _ := cmd.CombinedOutput()
		if got := cmd.ProcessState.ExitCode(); got != row.code {
			t.Errorf("%q ended with %d, %q; want %d", row.script, got, said, row.code)
		}
	}
}
