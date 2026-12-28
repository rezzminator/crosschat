package engine

import (
	"context"
	"errors"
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
	fail             map[string]int // the key whose next send lands and errors, that many times
	drop             bool           // that send does not land
	stale            bool           // the screen does not show what was typed yet
}

func (s *inputScreen) Capture(context.Context, terminal.Ref, int) (string, error) {
	if s.draft == "" || s.stale {
		return s.screen(s.ghost), nil
	}
	return s.screen(s.draft), nil
}

func (s *inputScreen) Keys(_ context.Context, _ terminal.Ref, keys []string, literal bool, _ time.Duration) error {
	s.keys = append(s.keys, keys...)
	var err error
	if s.fail[keys[0]] > 0 {
		s.fail[keys[0]]--
		if err = errors.New("no answer"); s.drop {
			return err
		}
	}
	if literal {
		s.draft += strings.Join(keys, "")
	} else {
		s.draft = s.draft[:len(s.draft)-1]
	}
	return err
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

// codexPromoScreen is Codex 0.180's promotion, its own chosen option, over the input.
func codexPromoScreen(input string) string {
	return "  Your 2026 Codex Recap\n\n› Watch now\n  Don’t ask again for 2026\n\n  ↑↓ choose · enter select · esc dismiss · type to continue\n\n\n› " + input +
		"\n\n  01a2b2d5 · /tmp/x · Full Access\n  ← for agents · ? for shortcuts"
}

func TestCodexInputIsTheOneBeneathAPromotion(t *testing.T) {
	promo := codexPromoScreen("")
	above := promo[:strings.Index(promo, "\n\n\n› ")]
	for _, row := range []struct {
		name, screen, text string
		shown              bool
	}{
		{"a suggestion", codexPromoScreen("Ask Codex to do anything"), "Ask Codex to do anything", true},
		{"a draft", codexPromoScreen("half a"), "half a", true},
		{"no input beneath", above, "", false},
		{"no offer to type", strings.Replace(promo, " · type to continue", "", 1), "", false},
		{"a trust question beneath", above + "\n\nTrust this folder?\n\n› 1. Yes\n  2. No", "", false},
		{"a trust question above", "Trust this folder?\n" + promo, "", false},
		{"a numbered question beneath", above + "\n\n› 1. Yes\n  2. No", "", false},
		{"a hooks review", "Hooks need review\n\n› \n\n  model low", "", false},
		{"an update", "Update now\n\n› \n\n  model low", "", false},
	} {
		if text, shown := (Codex{}).Input(row.screen); text != row.text || shown != row.shown {
			t.Errorf("%s: Input = %q, %v; want %q, %v", row.name, text, shown, row.text, row.shown)
		}
	}
}

func TestInputFreeTellsADraftFromASuggestion(t *testing.T) {
	looks.Clear() // of an earlier run in this process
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
		{"codex, a trust dialog", Codex{}, func(string) string { return "Trust this folder?\n\n› 1. Yes\n  2. No" }, "", "", "[false false false]", ""},
		{"claude, a blank screen", Claude{}, func(string) string { return "" }, "", "", "[false false false]", ""},
		{"codex, empty", Codex{}, codexInputScreen, "", "", "[true true true]", ""},
		{"codex, a promotion that offers typing", Codex{}, codexPromoScreen, "", "", "[true true true]", ""},
		{"codex, a suggestion beneath a promotion", Codex{}, codexPromoScreen, "", "Ask Codex to do anything", "[false true false]", "/ BSpace"},
		{"codex, a draft beneath a promotion", Codex{}, codexPromoScreen, "half a", "", "[false false false]", "/ BSpace"},
		{"codex, a promotion's words far above the input", Codex{}, func(string) string {
			return "• esc dismiss" + strings.Repeat("\n", 25) + "› \n\n  model low · /work"
		}, "", "", "[true true true]", ""},
		{"codex, a promotion's words in its own answer", Codex{}, func(string) string {
			return "• Run Update now,\n  then enter to select.\n\n› \n\n  model low · /work"
		}, "", "", "[true true true]", ""},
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

func TestDialogNamesWhatHoldsANewChat(t *testing.T) {
	rule := strings.Repeat("─", 40)
	for _, row := range []struct {
		name   string
		eng    any
		screen string
		text   string
	}{
		{"claude trust", Claude{}, "old\n" + rule + "\n Quick safety check\n /work/n\n\n ❯ 1. Yes, I trust this folder\n   2. No, exit\n", "Quick safety check\n/work/n\n❯ 1. Yes, I trust this folder\n2. No, exit"},
		{"claude trust, unnumbered", Claude{}, "Do you trust the files?\n❯ No, exit\n  Yes, I trust this folder\n", "Do you trust the files?\n❯ No, exit\nYes, I trust this folder"},
		{"claude permission", Claude{}, rule + "\nRun rm?\n❯ 1. Yes\n  2. No\n", "Run rm?\n❯ 1. Yes\n2. No"},
		{"claude input", Claude{}, claudeScreen(""), ""},
		{"claude numbered prose over the input", Claude{}, "1. one\n2. two\n" + claudeScreen("1. typed"), ""},
		{"claude blank", Claude{}, "", ""},
		{"codex trust", Codex{}, "Trust this folder?\n› 1. Yes\n  2. No\n", "Trust this folder?\n› 1. Yes\n2. No"},
		{"codex hooks", Codex{}, "Hooks need review\n  t trust all\n", "Hooks need review\nt trust all"},
		{"codex input", Codex{}, codexRuledScreen("1. typed"), ""},
		{"opencode permission", OpenCode{}, "△ Permission required\n  Allow once\n", "△ Permission required\nAllow once"},
		{"opencode idle", OpenCode{}, "Ask anything\n", ""},
	} {
		h, ok := row.eng.(Holder)
		if !ok {
			t.Fatalf("%s: the engine reads no dialog", row.name)
		}
		if text, held := h.Dialog(row.screen); text != row.text || held != (row.text != "") {
			t.Errorf("%s: Dialog = %q, %v; want %q", row.name, text, held, row.text)
		}
	}
}

// A screen that is slow to show the "/" says nothing of a draft: the next look asks again.
func TestInputFreeAsksAgainWhereTheScreenWasSlow(t *testing.T) {
	looks.Clear()
	wait := echoWait
	echoWait = 60 * time.Millisecond
	t.Cleanup(func() { echoWait = wait })
	b := &inputScreen{screen: codexRuledScreen, ghost: "Ask Codex to do anything", stale: true}
	var got []bool
	for range 3 {
		free, err := InputFree(context.Background(), Codex{}, b, "slow:1")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, free)
		b.stale = len(got) < 2
	}
	if fmt.Sprint(got) != "[false false true]" || strings.Join(b.keys, " ") != "/ BSpace / BSpace" {
		t.Errorf("InputFree = %v, keys %q; want [false false true], / BSpace / BSpace", got, b.keys)
	}
}

// A probe whose send fails must not leave its "/" in the input.
func TestInputFreeTakesBackAProbeWhoseSendFails(t *testing.T) {
	looks.Clear() // of an earlier run in this process
	for i, row := range []struct {
		name, key string
		drop      bool
		keys      string
	}{
		{"the slash lands unanswered", "/", false, "/ BSpace"},
		{"the slash is refused", "/", true, "/"},
		{"the removal fails once", "BSpace", true, "/ BSpace BSpace"},
		{"the removal lands unanswered", "BSpace", false, "/ BSpace"},
	} {
		t.Run(row.name, func(t *testing.T) {
			b := &inputScreen{screen: claudeScreen, draft: "half a", fail: map[string]int{}, drop: row.drop}
			ref := terminal.Ref(fmt.Sprintf("failing:%d", i))
			if free, err := InputFree(context.Background(), Claude{}, b, ref); free || err != nil {
				t.Fatalf("first look = %v, %v", free, err)
			}
			b.fail[row.key] = 1
			free, err := InputFree(context.Background(), Claude{}, b, ref)
			if free || b.draft != "half a" || strings.Join(b.keys, " ") != row.keys {
				t.Fatalf("InputFree = %v, %v, keys %q, input %q; want busy, %q, the draft alone", free, err, b.keys, b.draft, row.keys)
			}
		})
	}
}
