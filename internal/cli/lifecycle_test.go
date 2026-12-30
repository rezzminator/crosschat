package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestARefusedStartFailsAndLeavesNoChat(t *testing.T) {
	t.Setenv("CROSSCHAT_STATE", t.TempDir())
	code, out, errOut := runCLI(t, "", "new", "--engine", "omp", "--terminal", "none", "hi", "--", "--system-prompt", "x")
	if code != exitFailed || out != "" || !strings.Contains(errOut, "omp cannot start with --system-prompt") {
		t.Errorf("new = %d, stdout %q, stderr %q; want 1 and the refusal", code, out, errOut)
	}
	if code, out, errOut := runCLI(t, "", "ls", "--all", "--json"); code != 0 || strings.Contains(out, "chat_id") {
		t.Errorf("ls --all = %d, %q, %q; want no chat", code, out, errOut)
	}
}

func TestOverlayReplacesAnInheritedVariable(t *testing.T) {
	got := overlay([]string{"PATH=/bin", "CODEX_THREAD_ID=parent", "HOME=/h"}, []string{"CODEX_THREAD_ID=", "CROSSCHAT_CHAT=c1"})
	want := []string{"PATH=/bin", "HOME=/h", "CODEX_THREAD_ID=", "CROSSCHAT_CHAT=c1"}
	if !slices.Equal(got, want) {
		t.Errorf("overlay = %q; want %q", got, want)
	}
}
