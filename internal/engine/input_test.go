package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/terminal"
)

// inputScreen is a pane whose input holds draft, or draws ghost while empty.
type inputScreen struct {
	terminal.Backend // every other act panics
	screen           func(input string) string
	draft, ghost     string
	keys             []string
}

func (s *inputScreen) Capture(context.Context, terminal.Ref, int) (string, error) {
	if s.draft == "" {
		return s.screen(s.ghost), nil
	}
	return s.screen(s.draft), nil
}

func (s *inputScreen) Keys(_ context.Context, _ terminal.Ref, keys []string, literal bool, _ time.Duration) error {
	s.keys = append(s.keys, keys...)
	if literal {
		s.draft += strings.Join(keys, "")
	} else {
		s.draft = s.draft[:len(s.draft)-1]
	}
	return nil
}

func claudeScreen(input string) string {
	return "● Done.\n\n──────── pier ──\n❯\u00a0" + input + "\n────────────────\n  ⏵⏵ auto mode on"
}

func codexInputScreen(input string) string {
	return "• Done.\n\n› " + input + "\n\n  model low · /work"
}

// codexRuledScreen is Codex 0.180's screen: the input between two rules.
func codexRuledScreen(input string) string {
	rule := strings.Repeat("─", 40)
	return "› an earlier prompt\n\n• Done.\n\n  Local  ^x b cycle\n" + rule + "\n› " + input + "\n" + rule + "\n  model low · /work\n  ? for shortcuts"
}

func TestInputFreeTellsADraftFromASuggestion(t *testing.T) {
	for i, row := range []struct {
		name         string
		eng          Engine
		screen       func(string) string
		draft, ghost string
		want         string // the answer of three calls
		keys         string
	}{
		{"claude, empty", Claude{}, claudeScreen, "", "", "[true true true]", ""},
		{"claude, a suggestion", Claude{}, claudeScreen, "", "commit this", "[false true false]", "/ BSpace"},
		{"claude, a draft", Claude{}, claudeScreen, "half a", "", "[false false false]", "/ BSpace"},
		{"claude, a draft whose first line is empty", Claude{}, claudeScreen, "\n  second", "", "[false false false]", "/ BSpace"},
		{"claude, a dialog", Claude{}, func(string) string { return "Trust this folder?\n\n❯ 1. Yes\n  2. No" }, "", "", "[false false false]", ""},
		{"claude, a blank screen", Claude{}, func(string) string { return "" }, "", "", "[false false false]", ""},
		{"codex, empty", Codex{}, codexInputScreen, "", "", "[true true true]", ""},
		{"codex, a suggestion", Codex{}, codexInputScreen, "", "Explain this codebase", "[false true false]", "/ BSpace"},
		{"codex, a draft", Codex{}, codexInputScreen, "half a", "", "[false false false]", "/ BSpace"},
		{"codex between rules, empty", Codex{}, codexRuledScreen, "", "", "[true true true]", ""},
		{"codex between rules, a suggestion", Codex{}, codexRuledScreen, "", "Ask Codex to do anything", "[false true false]", "/ BSpace"},
		{"codex between rules, a draft", Codex{}, codexRuledScreen, "half a", "", "[false false false]", "/ BSpace"},
		{"opencode shows no input it reads", OpenCode{}, func(string) string { return "" }, "x", "", "[true true true]", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			b := &inputScreen{screen: row.screen, draft: row.draft, ghost: row.ghost}
			ref := terminal.Ref(fmt.Sprintf("fake:%d", i))
			var got []bool
			for range 3 {
				free, err := InputFree(context.Background(), row.eng, b, ref)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, free)
			}
			if fmt.Sprint(got) != row.want || strings.Join(b.keys, " ") != row.keys || b.draft != row.draft {
				t.Fatalf("InputFree = %v, keys %q, input %q; want %s, %q, %q", got, b.keys, b.draft, row.want, row.keys, row.draft)
			}
		})
	}
}
