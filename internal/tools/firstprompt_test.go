package tools

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
)

const (
	codexEmpty  = "• Ready.\n\n› \n\n  model low · /work"
	codexDraft  = "• Ready.\n\n› half a\n\n  model low · /work"
	codexRecap  = "  Your 2026 Codex Recap\n\n› Watch now\n  Don’t ask again for 2026\n\n  ↑↓ choose · enter select · esc dismiss · type to continue\n\n\n› \n\n  model low · /work"
	codexTrust  = "Trust this folder?\n\n› 1. Yes\n  2. No"
	firstPrompt = "this Codex chat has had no prompt yet: it takes messages from its first prompt on"
)

func shortWaits(t *testing.T) {
	t.Helper()
	p, a, f := joinPoll, joinAfter, finishLimit
	t.Cleanup(func() { joinPoll, joinAfter, finishLimit = p, a, f })
	joinPoll, joinAfter, finishLimit = 5*time.Millisecond, 0, 5*time.Second
}

// typed is the prompts among the terminal's calls.
func typed(calls []string) []string {
	return slices.DeleteFunc(calls, func(c string) bool { return !strings.HasPrefix(c, "prompt ") })
}

func TestWorkJoinTypesTheFirstPromptIntoACodexChatOnce(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	shortWaits(t)
	term := &fakeTerminal{screen: codexEmpty}
	withFakes(t, term)
	c := strangers(t, reg)["codex"]
	id, err := reg.Send(ctx, c, nil, "tester", "hello", false)
	if err != nil {
		t.Fatal(err)
	}
	// The first prompt's hooks run while the text is still being typed.
	drained := func(when string) {
		e := registry.Event{Kind: registry.Start, Engine: "codex", SessionID: c.SessionID, Source: "startup"}
		for _, kind := range []registry.Kind{registry.Start, registry.Prompt} {
			e.Kind = kind
			got, err := reg.Record(ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			expect(t, when+" chat of the hook", got.ChatID, c.ChatID)
		}
		msgs, err := reg.Claim(ctx, c.ChatID, registry.ByHook)
		expect(t, when+" hook drain", len(msgs), 0)
		expect(t, when+" hook drain error", err, nil)
	}
	term.typed = func() { drained("during typing") }
	if err := WorkJoin(ctx, reg, c.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "typed", typed(term.took()), []string{`prompt fake:8 "hello\n\n— crosschat message from a shell (tester); it has no reply address."`})
	drained("after typing")
	m, err := reg.Message(ctx, id)
	expect(t, "delivered", m.DeliveredAt != 0 && m.FailedReason == "" && err == nil, true)
}

func TestWorkJoinKeepsTypingUntilTheCodexChatHasItsMail(t *testing.T) {
	const signed = "\n\n— crosschat message from a shell (tester); it has no reply address."
	hello := `prompt fake:8 ` + strconv.Quote("hello"+signed)
	for _, row := range []struct {
		name    string
		bodies  []string
		refused int
		want    []string
	}{
		{"a terminal that refuses the first paste", []string{"hello"}, 1, []string{hello, hello}},
		{"a command ahead, which starts no turn", []string{"/compact", "hello"}, 0, []string{`prompt fake:8 "/compact"`, hello}},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			reg, _ := fleet(t)
			shortWaits(t)
			term := &fakeTerminal{screen: codexEmpty, refused: row.refused}
			withFakes(t, term)
			c := strangers(t, reg)["codex"]
			var ids []int64
			for _, body := range row.bodies {
				id, err := reg.Send(ctx, c, nil, "tester", body, false)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			if err := WorkJoin(ctx, reg, c.ChatID); err != nil {
				t.Fatal(err)
			}
			expect(t, "typed", typed(term.took()), row.want)
			for _, id := range ids {
				m, err := reg.Message(ctx, id)
				expect(t, "delivered", m.DeliveredAt != 0 && err == nil, true)
			}
		})
	}
}

func TestWorkJoinNeverTypesWhereTheInputIsNotPlainAndEmpty(t *testing.T) {
	for _, row := range []struct {
		name, screen string
		noPane       bool
	}{
		{"a draft", codexDraft, false},
		{"a promotion over a draft", strings.Replace(codexRecap, "› \n", "› half a\n", 1), false},
		{"a promotion that offers no typing", strings.Replace(codexRecap, " · type to continue", "", 1), false},
		{"a trust dialog", codexTrust, false},
		{"a blank screen", "\n", false},
		{"no pane", codexEmpty, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			reg, _ := fleet(t)
			shortWaits(t)
			finishLimit = 30 * time.Millisecond
			term := &fakeTerminal{screen: row.screen}
			withFakes(t, term)
			c := strangers(t, reg)["codex"]
			if row.noPane {
				none := ""
				if _, err := reg.Set(ctx, c.ChatID, registry.Patch{Terminal: &none}); err != nil {
					t.Fatal(err)
				}
			}
			id, err := reg.Send(ctx, c, nil, "tester", "hello", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := WorkJoin(ctx, reg, c.ChatID); err != nil {
				t.Fatal(err)
			}
			calls := term.took()
			expect(t, "typed", typed(calls), []string{})
			if !strings.HasSuffix(row.name, "draft") { // a draft takes the one probe character, taken back
				for _, call := range calls {
					if strings.HasPrefix(call, "keys ") {
						t.Errorf("terminal call %q; want no key", call)
					}
				}
			}
			m, err := reg.Message(ctx, id)
			expect(t, "the waiting message", m.FailedReason, firstPrompt)
			expect(t, "undelivered", m.DeliveredAt == 0 && m.ClaimedAt == 0 && err == nil, true)
		})
	}
}

func TestAskTypesTheFirstPromptAndReturnsTheAnswer(t *testing.T) {
	for name, screen := range map[string]string{"an empty input": codexEmpty, "beneath a promotion": codexRecap} {
		t.Run(name, func(t *testing.T) { askTypesTheFirstPrompt(t, screen) })
	}
}

func askTypesTheFirstPrompt(t *testing.T, screen string) {
	ctx := context.Background()
	reg, _ := fleet(t)
	shortWaits(t)
	term := &fakeTerminal{screen: screen}
	withFakes(t, term)
	c := strangers(t, reg)["codex"]
	term.typed = func() {
		for _, e := range []registry.Event{{Kind: registry.Prompt, Prompt: "hello"}, {Kind: registry.Stop, Answer: "hi back"}} {
			e.Engine, e.SessionID, e.At = "codex", c.SessionID, time.Now().Add(time.Millisecond)
			if _, err := reg.Record(ctx, e); err != nil {
				t.Error(err)
			}
		}
	}
	short, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	joined := make(chan struct{})
	go func() { // the worker the message starts, run here
		defer close(joined)
		for short.Err() == nil {
			if m, err := reg.Unclaimed(short, -1000); err == nil && len(m) > 0 {
				if err := WorkJoin(short, reg, c.ChatID); err != nil {
					t.Error(err)
				}
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	res, err := Run(short, reg, nil, "ask", []byte(`{"to":"old-codex","message":"hello","timeout":20,"settle":0}`))
	<-joined
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "answer", res.Text, "hi back")
	expect(t, "typed", len(typed(term.took())), 1)
}

// An ask that cannot be typed does not wait out its timeout.
func TestAskOfAHeldFirstPromptSaysWhy(t *testing.T) {
	for _, row := range []struct {
		name    string
		term    *fakeTerminal
		created bool // its process is not found
		want    string
	}{
		{"a dialog", &fakeTerminal{screen: codexTrust}, false, firstPrompt},
		{"a terminal that takes no paste", &fakeTerminal{screen: codexEmpty, refused: 99}, false, "codex wake of chat %s: paste refused"},
		{"a process nobody found", &fakeTerminal{screen: codexEmpty}, true, firstPrompt + " (its process has not been found)"},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			reg, _ := fleet(t)
			shortWaits(t)
			grace := heldGrace
			t.Cleanup(func() { heldGrace = grace })
			heldGrace = 20 * time.Millisecond
			withFakes(t, row.term)
			c := strangers(t, reg)["codex"]
			if row.created {
				var err error
				if c, err = reg.Mint(ctx, registry.Chat{Engine: "codex", Terminal: "fake:20"}); err != nil {
					t.Fatal(err)
				}
			}
			short, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			work, stop := context.WithCancel(short)
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				for work.Err() == nil {
					if m, err := reg.Unclaimed(work, -1000); err == nil && len(m) > 0 {
						_ = WorkJoin(work, reg, c.ChatID) // ends with the cancel below
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			res, err := Run(short, reg, nil, "ask", []byte(`{"to":"`+c.ChatID+`","message":"hello","timeout":600}`))
			stop()
			<-joined
			if !errors.Is(err, ErrAskUndelivered) {
				t.Fatalf("ask = %v; want %v", err, ErrAskUndelivered)
			}
			expect(t, "ask", res.Data.(askData).Error, "not delivered, the message waits: "+strings.Replace(row.want, "%s", c.ChatID, 1))
		})
	}
}
