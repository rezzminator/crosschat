package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

const (
	emptyInput = "● Done.\n────────\n❯ \n────────\n"
	draftInput = "● Done.\n────────\n❯ half a\n────────\n"
)

// strangers adds a chat of each engine that runs on this process in a pane
// and never loaded crosschat.
func strangers(t *testing.T, reg *registry.Registry) map[string]registry.Chat {
	t.Helper()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]registry.Chat{}
	for i, eng := range registry.Engines {
		c, err := reg.Record(context.Background(), registry.Event{Kind: registry.Refresh, Engine: eng, SessionID: "old-" + eng, Name: "old-" + eng, NameSource: "user",
			HostPID: os.Getpid(), HostStart: start, Terminal: fmt.Sprintf("fake:%d", i+7)})
		if err != nil {
			t.Fatal(err)
		}
		out[eng] = c
	}
	return out
}

// prompted gives c the history of a chat that was open before crosschat.
func prompted(t *testing.T, reg *registry.Registry, c registry.Chat) {
	t.Helper()
	if _, err := reg.Record(context.Background(), registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID,
		Said: registry.Said{Prompt: "earlier", PromptAt: t0.UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
}

func TestJoinStartsWhatEachEngineNeeds(t *testing.T) {
	reg, chats := fleet(t)
	workers := withFakes(t, &fakeTerminal{})
	ctx := context.Background()
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: "s-alpha", Source: "exit"}); err != nil {
		t.Fatal(err)
	}
	old := strangers(t, reg)
	self := proc.Process{PID: old["claude"].HostPID, Start: old["claude"].HostStart}
	if err := reg.Load(ctx, "opencode", self, self); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ args, text, err, workers string }{
		{`{"chat":"old-claude"}`, `"old-claude" (` + old["claude"].ChatID + `): loads crosschat once it is idle and its input is empty`, "", "[join --chat " + old["claude"].ChatID + "]"},
		{`{"chat":"old-codex"}`, `"old-codex" (` + old["codex"].ChatID + `): restarts in place once its turn ends`, "", "[reload --chat " + old["codex"].ChatID + " --ordered]"},
		{`{"chat":"old-opencode"}`, `"old-opencode" (` + old["opencode"].ChatID + `): crosschat reaches it already`, "", "[]"},
		{`{"all":true}`, `"old-claude" (` + old["claude"].ChatID + `): loads crosschat once it is idle and its input is empty` + "\n" +
			`"old-codex" (` + old["codex"].ChatID + `): restarts in place once its turn ends` + "\n" +
			`"old-omp" (` + old["omp"].ChatID + `): restarts in place once its turn ends`, "", "[join --chat " + old["claude"].ChatID + " reload --chat " + old["omp"].ChatID + " --ordered]"}, // the codex restart already waits
		{`{"chat":"gamma"}`, "", "join: chat " + chats["gamma"].ChatID + ": the chat is not running", "[]"},
		{`{}`, "", "join: give chat or all, one of them", "[]"},
		{`{"chat":"beta","all":true}`, "", "join: give chat or all, one of them", "[]"},
	} {
		*workers = nil
		res, err := run(t, reg, nil, "join", row.args)
		expect(t, "join "+row.args, res.Text, row.text)
		expect(t, "join "+row.args+" error", errText(err), row.err)
		expect(t, "join "+row.args+" workers", fmt.Sprint(*workers), row.workers)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestWorkJoinLoadsClaudeAndSaysWhatOthersNeed(t *testing.T) {
	ctx := context.Background()
	defer func(p, w, a time.Duration) { joinPoll, loadWait, joinAfter = p, w, a }(joinPoll, loadWait, joinAfter)
	joinPoll, loadWait = 5*time.Millisecond, 50*time.Millisecond
	for _, row := range []struct {
		name, engine string
		kill, noPane bool
		after        time.Duration // how old its process must be
		loads        bool
		calls        []string
		reason       func(id string) string
	}{
		{"claude loads it", "claude", false, false, 0, true, []string{"capture fake:7 60", `prompt fake:7 "/reload-plugins"`}, func(string) string { return "" }},
		{"claude without the plugin", "claude", false, false, 0, false, []string{"capture fake:7 60", `prompt fake:7 "/reload-plugins"`}, func(string) string {
			return "/reload-plugins did not load crosschat: its plugin is not installed and enabled in this chat's Claude Code home"
		}},
		{"claude in a plain window", "claude", false, true, 0, false, nil, func(id string) string {
			return "this chat was open before crosschat was installed; type /reload-plugins in it (chat " + id + " runs in a terminal crosschat does not know: no terminal)"
		}},
		{"a kill pending", "claude", true, false, 0, false, nil, func(string) string { return "" }},
		{"codex", "codex", false, false, 0, false, nil, func(id string) string {
			return "this chat was open before crosschat was installed and loads it only at a start: `crosschat join " + id + "` restarts it in place"
		}},
		{"a young process loads it by itself", "claude", false, false, time.Hour, true, nil, func(string) string { return "" }},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, _ := fleet(t)
			term := &fakeTerminal{screen: emptyInput}
			withFakes(t, term)
			c := strangers(t, reg)[row.engine]
			if row.engine == "codex" {
				prompted(t, reg, c)
			}
			joinAfter = row.after
			none, at := "", time.Now().UnixMilli()
			patch := registry.Patch{}
			if row.noPane {
				patch.Terminal = &none
			}
			if row.kill {
				patch.KillAt = &at
			}
			if _, err := reg.Set(ctx, c.ChatID, patch); err != nil {
				t.Fatal(err)
			}
			if row.loads {
				self := proc.Process{PID: c.HostPID, Start: c.HostStart}
				term.typed = func() {
					if err := reg.Load(ctx, "claude", self, self); err != nil {
						t.Error(err)
					}
				}
				if row.after > 0 {
					time.AfterFunc(20*time.Millisecond, term.typed)
				}
			}
			id, err := reg.Send(ctx, c, nil, "tester", "hello", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := WorkJoin(ctx, reg, c.ChatID); err != nil {
				t.Fatal(err)
			}
			expect(t, "terminal calls", term.took(), row.calls)
			m, err := reg.Message(ctx, id)
			expect(t, "the waiting message", fmt.Sprintf("%q %d %v", m.FailedReason, m.DeliveredAt, err), fmt.Sprintf("%q 0 <nil>", row.reason(c.ChatID)))
			if c, err = reg.Get(ctx, c.ChatID); err != nil || c.RunnerPID != 0 {
				t.Errorf("runner after the join = %d, %v; want none", c.RunnerPID, err)
			}
		})
	}
}

// A draft a person left in the input is never typed into: the joiner waits,
// says so on the mail, and gives up when the chat ends.
func TestWorkJoinLeavesADraftAlone(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	defer func(p, a time.Duration) { joinPoll, joinAfter = p, a }(joinPoll, joinAfter)
	joinPoll, joinAfter = 5*time.Millisecond, 0
	term := &fakeTerminal{screen: draftInput}
	withFakes(t, term)
	c := strangers(t, reg)["claude"]
	id, err := reg.Send(ctx, c, nil, "tester", "hello", false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- WorkJoin(ctx, reg, c.ChatID) }()
	want := "this chat was open before crosschat was installed and loads it once it is idle and its input is empty"
	var m registry.Message
	for deadline := time.Now().Add(5 * time.Second); m.FailedReason != want && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if m, err = reg.Message(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, "the waiting message", m.FailedReason, want)
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: c.SessionID, Source: "exit"}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, call := range term.took() {
		if call != "capture fake:7 60" && call != "keys fake:7 [/] literal=true pause=0s" && call != "keys fake:7 [BSpace] literal=false pause=0s" {
			t.Errorf("terminal call %q; want only reads and the one character taken back", call)
		}
	}
}

// Whoever sends to a chat crosschat is not loaded in is told that the message
// waits and what brings it in; a process that may still be loading is not
// called old, and an ask does not sit out its timeout for a restart.
func TestASenderIsToldThatTheMessageWaits(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	withFakes(t, &fakeTerminal{screen: emptyInput})
	old := strangers(t, reg)
	prompted(t, reg, old["codex"])
	defer func(a, w time.Duration) { joinAfter, deliveryWait = a, w }(joinAfter, deliveryWait)
	deliveryWait = time.Millisecond
	start, err := proc.Start(os.Getppid()) // another process than old-codex's: one Codex shows one thread
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: "codex", SessionID: "s-new", Name: "new-codex", NameSource: "user",
		HostPID: os.Getppid(), HostStart: start, Terminal: "fake:20"}); err != nil {
		t.Fatal(err)
	}
	restart := "not delivered, the message waits: this chat was open before crosschat was installed and loads it only at a start: `crosschat join " + old["codex"].ChatID + "` restarts it in place"
	free := "not delivered, the message waits: this chat was open before crosschat was installed and loads it once it is idle and its input is empty"
	for _, row := range []struct {
		name, to, want string
		after          time.Duration
	}{
		{"codex", "old-codex", restart, 0},
		{"claude", "old-claude", free, 0},
		{"a young process", "old-codex", "the receiver is running and has not picked it up yet", time.Hour},
		{"codex with no prompt yet", "new-codex", "not delivered, the message waits: this Codex chat has had no prompt yet: it takes messages from its first prompt on", 0},
	} {
		joinAfter = row.after
		res, err := run(t, reg, nil, "call", `{"to":"`+row.to+`","message":"hello"}`)
		if err != nil {
			t.Fatal(err)
		}
		d := res.Data.(callData)
		expect(t, row.name, d.Delivery+": "+d.Reason, "queued: "+row.want)
		expect(t, row.name+" text", res.Text, fmt.Sprintf("message %d to %q (idle): queued: %s", d.MessageID, row.to, row.want))
	}
	joinAfter = 0
	short, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := Run(short, reg, nil, "ask", []byte(`{"to":"old-codex","message":"hello","timeout":600}`))
	if !errors.Is(err, ErrAskUndelivered) {
		t.Fatalf("ask = %v; want %v", err, ErrAskUndelivered)
	}
	expect(t, "ask", res.Data.(askData).Error, restart)
}

// A turn that starts while the input is looked at is never typed into.
func TestWorkJoinTypesNothingIntoATurnThatJustBegan(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	defer func(p, w, a time.Duration) { joinPoll, loadWait, joinAfter = p, w, a }(joinPoll, loadWait, joinAfter)
	joinPoll, loadWait, joinAfter = 5*time.Millisecond, 50*time.Millisecond, 0
	term := &fakeTerminal{screen: emptyInput}
	withFakes(t, term)
	c := strangers(t, reg)["claude"]
	at := time.Now().UnixMilli()
	term.seen = func() {
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: c.SessionID, State: registry.StateBusy}); err != nil {
			t.Error(err)
		}
		if _, err := reg.Set(ctx, c.ChatID, registry.Patch{KillAt: &at}); err != nil {
			t.Error(err)
		}
	}
	if err := WorkJoin(ctx, reg, c.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "terminal calls", term.took(), []string{"capture fake:7 60"})
}
