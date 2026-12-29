package tools

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// A closed chat is woken only by mail that asks for it, one headless turn at a
// time; once it is killed, only by a schedule, which brings it back.
func TestWakingMailRunsAClosedChatsTurn(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	workers := withFakes(t, nil)
	t.Setenv("CROSSCHAT_WORKER_BIN", "/usr/bin/true")
	gamma := chats["gamma"]
	took := func() []string {
		out := *workers
		*workers = nil
		return out
	}
	due := func(id string, wake bool) {
		t.Helper()
		if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: id, Body: "tick", NextAt: time.Now().Add(-time.Minute).UnixMilli(), Wake: wake}); err != nil {
			t.Fatal(err)
		}
		if err := FireDue(ctx, reg); err != nil {
			t.Fatal(err)
		}
	}

	due(gamma.ChatID, false)
	res, err := run(t, reg, nil, "call", `{"to":"gamma","message":"waits"}`)
	expect(t, "call", []any{res.Text, err}, []any{`message 2 to "gamma" (ended): queued: the receiver is not running; it gets the message when it is resumed`, nil})
	expect(t, "no wake asked", took(), []string(nil))

	res, err = run(t, reg, nil, "call", `{"to":"gamma","message":"now","wake":true}`)
	expect(t, "call with wake", []any{res.Text, err}, []any{`message 3 to "gamma" (ended): queued: the receiver is not running; one headless turn delivers it`, nil})
	expect(t, "the turn it starts", took(), []string{"turn --chat " + gamma.ChatID})

	// the next pass, as after a reboot, starts it again while the mail waits
	if err := FireDue(ctx, reg); err != nil {
		t.Fatal(err)
	}
	expect(t, "still waiting", took(), []string{"turn --chat " + gamma.ChatID})

	// a chat with a live runner is left to it
	runner := exec.Command("sleep", "60")
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runner.Process.Kill(); runner.Wait() })
	start, err := proc.Start(runner.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if won, err := reg.ClaimRunner(ctx, gamma.ChatID, runner.Process.Pid, start); err != nil || !won {
		t.Fatal(won, err)
	}
	if err := FireDue(ctx, reg); err != nil {
		t.Fatal(err)
	}
	expect(t, "a runner holds it", took(), []string(nil))
	if err := reg.ReleaseRunner(ctx, gamma.ChatID, runner.Process.Pid); err != nil {
		t.Fatal(err)
	}

	// a killed chat stays closed for a message, and a waking schedule brings it back
	if _, err := run(t, reg, nil, "kill", `{"chat":"gamma"}`); err != nil {
		t.Fatal(err)
	}
	took()
	due(gamma.ChatID, false)
	expect(t, "killed", took(), []string(nil))
	due(gamma.ChatID, true)
	expect(t, "killed, a waking schedule", took(), []string{"turn --chat " + gamma.ChatID})
	c, err := reg.Get(ctx, gamma.ChatID)
	expect(t, "its kill", []any{c.KilledAt, err}, []any{int64(0), nil})
}

func TestAWakingScheduleDeliversToAClosedChat(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	workers := withFakes(t, nil)
	t.Setenv("CROSSCHAT_WORKER_BIN", "/usr/bin/true")
	bin, argvFile := fakeClaude(t, `{"result":"done","session_id":"s-wake","is_error":false}`)
	if _, err := run(t, reg, nil, "new", `{"name":"z1","directory":"`+t.TempDir()+`","bin":"`+bin+`"}`); err != nil {
		t.Fatal(err)
	}
	z := byName(t, reg, "z1")
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: z.SessionID, ChatID: z.ChatID, Source: "ended"}); err != nil {
		t.Fatal(err)
	}
	*workers = nil
	res, err := run(t, reg, nil, "schedule", `{"action":"set","in":"1h","prompt":"later","chat":"z1","wake":true}`)
	if row, ok := res.Data.(scheduleRow); err != nil || !ok || !row.Wake {
		t.Fatalf("schedule set with wake = %+v, %v; want wake", res.Data, err)
	}
	if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: z.ChatID, Body: "tick", NextAt: time.Now().Add(-time.Minute).UnixMilli(), Wake: true}); err != nil {
		t.Fatal(err)
	}
	if err := FireDue(ctx, reg); err != nil {
		t.Fatal(err)
	}
	expect(t, "worker", *workers, []string{"turn --chat " + z.ChatID})
	if err := WorkTurn(ctx, reg, z.ChatID); err != nil {
		t.Fatal(err)
	}
	argv, _ := os.ReadFile(argvFile)
	m, err := reg.Message(ctx, 1)
	if err != nil || m.DeliveredAt == 0 || !strings.Contains(string(argv), "-- tick\n") {
		t.Errorf("woken turn: message %+v, %v; argv %q; want tick delivered", m, err, argv)
	}
	expect(t, "the chat stays closed", byName(t, reg, "z1").State, "ended")

	// call with wake and wait waits for the answer of the turn it starts
	turned := make(chan error, 1)
	startWorker = func(context.Context, string, ...string) error {
		go func() {
			time.Sleep(50 * time.Millisecond) // the call is already waiting
			turned <- WorkTurn(context.Background(), reg, z.ChatID)
		}()
		return nil
	}
	res, err = run(t, reg, nil, "call", `{"to":"z1","message":"and now","wake":true,"wait":20}`)
	if err != nil {
		t.Fatal(err)
	}
	if d := res.Data.(callData); d.Delivery != "delivered" || !d.Answered || d.Answer != "done" || d.TimedOut {
		t.Errorf("call --wake --wait to a closed chat = %+v; want delivered and answered done", d)
	}
	if err := <-turned; err != nil {
		t.Fatal(err)
	}
}

// A woken turn that fails before it takes the message is reported as that
// failure, at once, never as a wait that timed out.
func TestCallSaysWhyAWokenTurnDidNotDeliver(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	withFakes(t, nil)
	gamma := chats["gamma"]
	startWorker = func(context.Context, string, ...string) error {
		msgs, err := reg.Claim(ctx, gamma.ChatID, registry.ByWake)
		if err != nil || len(msgs) != 1 {
			return fmt.Errorf("claimed %v: %w", msgs, err)
		}
		if err := reg.Release(ctx, msgs[0].ID, msgs[0].ClaimedAt, "no binary"); err != nil {
			return err
		}
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: gamma.Engine, SessionID: gamma.SessionID, Error: "no binary"}); err != nil {
			return err
		}
		_, err = reg.Record(ctx, registry.Event{Kind: registry.End, Engine: gamma.Engine, SessionID: gamma.SessionID, Source: "ended"})
		return err
	}
	res, err := run(t, reg, nil, "call", `{"to":"gamma","message":"now","wake":true,"wait":5}`)
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(callData)
	expect(t, "call", []any{d.Delivery, d.TimedOut, d.Reason}, []any{"queued", false, "the receiver's headless turn failed, the message waits: no binary"})
}

// A chat that ends during the wait is told as ended, a silent one as a
// timeout; a wait no clock can hold is refused.
func TestAwaitTurnTellsAnEndedChatFromATimeout(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	for _, row := range []struct {
		chat, outcome string
		err           error
	}{
		{"gamma", "ended", ErrNotRunning},
		{"alpha", "timeout", ErrAskTimeout},
	} {
		d := &turnData{}
		err := awaitTurn(ctx, reg, chats[row.chat].ChatID, 0, 0, 0, time.Now(), startLog(ctx, chats[row.chat]), d)
		expect(t, row.chat, []any{d.Outcome, err}, []any{row.outcome, row.err})
	}
	most := int(math.MaxInt64 / int64(time.Second))
	for _, row := range []struct {
		timeout, settle int
		err             string
	}{
		{most, most, ""},
		{most + 1, 0, "ask: timeout and settle are seconds, at most 9223372036"},
		{0, most + 1, "ask: timeout and settle are seconds, at most 9223372036"},
		{-1, 0, "ask: timeout and settle are seconds, not negative"},
	} {
		_, _, err := waitFlags("ask", &row.timeout, &row.settle, AskTimeout)
		expect(t, fmt.Sprintf("wait %d %d", row.timeout, row.settle), errText(err), row.err)
	}
}

// A transcript's count is what the chat added since the wait began: nothing
// older when it could first be opened only later, all of a successor's.
func TestTurnLogCountsOnlyWhatTheWaitAdded(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	said := func(text string) string {
		return `{"type":"response_item","timestamp":"2026-01-02T03:04:08Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + text + `"}]}}` + "\n"
	}
	write := func(path, text string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "state_5.sqlite"), []byte("not a database, only text"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := registry.Chat{Engine: "codex", SessionID: "bbbbbbbb-1111-2222-3333-444444444444", Home: dir, TranscriptPath: filepath.Join(dir, "one.jsonl")}
	late := startLog(ctx, c)
	write(c.TranscriptPath, said("old"))
	late.read(c)
	write(c.TranscriptPath, said("new"))
	late.read(c)
	expect(t, "opened late", late.lines, []string{"A new"})

	l := startLog(ctx, c)
	next := c
	next.SessionID, next.TranscriptPath = "cccccccc-1111-2222-3333-444444444444", filepath.Join(dir, "two.jsonl")
	write(next.TranscriptPath, said("after the clear"))
	l.read(next)
	expect(t, "a successor transcript", l.lines, []string{"A after the clear"})
}
