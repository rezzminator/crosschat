package cli

import (
	"slices"
	"testing"
)

func TestOverlayReplacesAnInheritedVariable(t *testing.T) {
	got := overlay([]string{"PATH=/bin", "CODEX_THREAD_ID=parent", "HOME=/h"}, []string{"CODEX_THREAD_ID=", "CROSSCHAT_CHAT=c1"})
	want := []string{"PATH=/bin", "HOME=/h", "CODEX_THREAD_ID=", "CROSSCHAT_CHAT=c1"}
	if !slices.Equal(got, want) {
		t.Errorf("overlay = %q; want %q", got, want)
	}
}
