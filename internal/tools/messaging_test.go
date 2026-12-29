package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/link"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// receiver is a stand-in for beta's own process: it takes beta's mail the way
// the waker does, then does each step in order.
func receiver(t *testing.T, reg *registry.Registry, steps ...func(msgs []registry.Message)) {
	t.Helper()
	ctx := context.Background()
	beta, err := reg.ByName(ctx, "beta")
	if err != nil || len(beta) != 1 {
		t.Fatalf("beta = %v, %v", beta, err)
	}
	go func() {
		for _, step := range steps {
			for i := 0; i < 400; i++ {
				msgs, err := reg.Claim(ctx, beta[0].ChatID, registry.ByWake)
				if err == nil && len(msgs) > 0 {
					for _, m := range msgs {
						reg.Delivered(ctx, m.ID)
					}
					step(msgs)
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
}

func betaStop(reg *registry.Registry, answer, failure string) {
	time.Sleep(10 * time.Millisecond) // the answer comes after the delivery's millisecond
	reg.Record(context.Background(), registry.Event{Kind: registry.Stop, Engine: "codex", SessionID: "s-beta", Answer: answer, Error: failure})
}

func TestCallFullForm(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	alpha := chats["alpha"]

	res, err := run(t, reg, &alpha, "call", `{"to":"beta","message":"one","then":["two","three"],"force_now":true}`)
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(callData)
	if len(d.Then) != 2 {
		t.Fatalf("then rows = %v; want 2", d.Then)
	}
	ids := []int64{d.MessageID, d.Then[0], d.Then[1]}
	for i, want := range []struct {
		body      string
		after     int64
		interrupt bool
	}{{"one", 0, true}, {"two", ids[0], false}, {"three", ids[1], false}} {
		m, err := reg.Message(ctx, ids[i])
		if err != nil || m.Body != want.body || m.AfterID != want.after || m.Interrupt != want.interrupt {
			t.Errorf("row %d = body %q after %d interrupt %v, %v; want %q after %d interrupt %v", i, m.Body, m.AfterID, m.Interrupt, err, want.body, want.after, want.interrupt)
		}
	}

	// A call that crossed a link names the link's reply address, not the shell user.
	linked := link.WithReplyVia(ctx, "far:sender")
	if _, err := Run(linked, reg, nil, "call", json.RawMessage(`{"to":"gamma","message":"over a link"}`)); err != nil {
		t.Fatal(err)
	}
	gamma, _ := reg.Message(ctx, ids[2]+1)
	if gamma.Body != "over a link" || gamma.FromLabel != "far:sender" {
		t.Errorf("link call row = %q from %q; want %q from %q", gamma.Body, gamma.FromLabel, "over a link", "far:sender")
	}

	// An empty then row and both ways of naming receivers are refused.
	for _, bad := range []struct{ args, want string }{
		{`{"to":"beta","message":"x","then":[""]}`, "call: a then message is empty"},
		{`{"to":"beta","targets":["gamma"],"message":"x"}`, "call: give to or targets, one of them"},
		{`{"message":"x"}`, "call: give to or targets, one of them"},
	} {
		if _, err := run(t, reg, &alpha, "call", bad.args); err == nil || err.Error() != bad.want {
			t.Errorf("call %s: error %v; want %q", bad.args, err, bad.want)
		}
	}
}

// A chat read as ended and opened before its message is stored is told as
// running; one that only a waking turn of another call holds is still closed.
func TestCallToAChatOpenedMeanwhile(t *testing.T) {
	for _, row := range []struct {
		name, opened, delivery, state, reason string
	}{
		{"opened, and it took the message", "", "delivered", "idle", ""},
		{"held by a waking turn", ", runner_pid = host_pid, runner_start = host_start", "queued", "ended", "the receiver is not running; it gets the message when it is resumed"},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, chats := fleet(t)
			alpha, gamma := chats["alpha"], chats["gamma"]
			db, err := sql.Open("sqlite", reg.Path())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("UPDATE chat SET host_pid = ?, host_start = ? WHERE chat_id = ?", alpha.HostPID, alpha.HostStart, gamma.ChatID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("CREATE TRIGGER opened AFTER INSERT ON message BEGIN UPDATE chat SET state = 'idle'" + row.opened + " WHERE chat_id = NEW.to_chat; UPDATE message SET delivered_at = NEW.created_at WHERE message_id = NEW.message_id AND '" + row.delivery + "' = 'delivered'; END"); err != nil {
				t.Fatal(err)
			}
			res, err := run(t, reg, nil, "call", `{"to":"gamma","message":"hi"}`)
			if err != nil {
				t.Fatal(err)
			}
			d := res.Data.(callData)
			expect(t, "call", []any{d.Delivery, d.ToState, d.Reason}, []any{row.delivery, row.state, row.reason})
		})
	}
}

func TestCallEveryTarget(t *testing.T) {
	reg, chats := fleet(t)
	alpha := chats["alpha"]
	res, err := run(t, reg, &alpha, "call", `{"targets":["gamma","nobody"],"message":"all"}`)
	var partial *PartialError
	if !errors.As(err, &partial) || err.Error() != "call: 1 of 2 receivers did not take the message" {
		t.Fatalf("error = %v; want a PartialError naming 1 of 2", err)
	}
	each := res.Data.(callEach)
	id := each.Targets[0].Call.MessageID
	want := `message ` + jsonInt(id) + ` to "gamma" (ended): queued: the receiver is not running; it gets the message when it is resumed` + "\n" + `nobody: not sent: no chat matches "nobody"`
	if partial.Text != want {
		t.Errorf("report = %q; want %q", partial.Text, want)
	}
	ok, err := run(t, reg, &alpha, "call", `{"targets":["gamma"],"message":"just one"}`)
	if err != nil || len(ok.Data.(callEach).Targets) != 1 || ok.Text[:7] != "message" {
		t.Errorf("all-taken call = %q, %v; want no error and one line", ok.Text, err)
	}
}

func TestAskOutcomes(t *testing.T) {
	reg, chats := fleet(t)
	alpha := chats["alpha"]
	ctx := context.Background()
	for _, tc := range []struct {
		name, args string
		steps      func(reg *registry.Registry) []func([]registry.Message)
		outcome    string
		answer     string
		failure    string
		interleave int
		err        error
	}{
		{"answered", `{"to":"beta","message":"q1","settle":0}`, func(r *registry.Registry) []func([]registry.Message) {
			return []func([]registry.Message){func([]registry.Message) { betaStop(r, "a1", "") }}
		}, "answered", "a1", "", 0, nil},
		{"another message delivered meanwhile", `{"to":"beta","message":"q2","settle":0}`, func(r *registry.Registry) []func([]registry.Message) {
			return []func([]registry.Message){func([]registry.Message) {
				time.Sleep(10 * time.Millisecond)
				r.Post(ctx, registry.Mail{To: chats["beta"], FromLabel: "other", Body: "intruder"})
			}, func([]registry.Message) { betaStop(r, "a2", "") }}
		}, "superseded", "a2", "", 1, ErrAskSuperseded},
		{"turn error", `{"to":"beta","message":"q3","settle":0}`, func(r *registry.Registry) []func([]registry.Message) {
			return []func([]registry.Message){func([]registry.Message) { betaStop(r, "", "boom") }}
		}, "turn_error", "", "boom", 0, ErrAskTurnFailed},
		{"follow-on turn inside the settle", `{"to":"beta","message":"q4","settle":1}`, func(r *registry.Registry) []func([]registry.Message) {
			return []func([]registry.Message){func([]registry.Message) {
				betaStop(r, "first", "")
				time.Sleep(200 * time.Millisecond)
				r.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "codex", SessionID: "s-beta", Prompt: "follow-on"})
				betaStop(r, "second", "")
			}}
		}, "answered", "second", "", 0, nil},
		{"no answer in time", `{"to":"beta","message":"q5","timeout":1,"settle":0}`, func(r *registry.Registry) []func([]registry.Message) {
			return []func([]registry.Message){func([]registry.Message) {}}
		}, "timeout", "", "", 0, ErrAskTimeout},
		{"never delivered", `{"to":"beta","message":"q6","timeout":1}`, func(*registry.Registry) []func([]registry.Message) { return nil },
			"undelivered", "", "", 0, ErrAskUndelivered},
	} {
		// Mail an earlier row left behind would be claimed with this row's.
		for _, c := range chats {
			msgs, _ := reg.Claim(ctx, c.ChatID, registry.ByHook)
			for _, m := range msgs {
				reg.Delivered(ctx, m.ID)
			}
		}
		receiver(t, reg, tc.steps(reg)...)
		res, err := run(t, reg, &alpha, "ask", tc.args)
		if !errors.Is(err, tc.err) {
			t.Fatalf("%s: error = %v; want %v", tc.name, err, tc.err)
		}
		d := res.Data.(askData)
		if d.Outcome != tc.outcome || d.Answer != tc.answer || d.Error != tc.failure || len(d.Interleaved) != tc.interleave {
			t.Errorf("%s: ask = %+v; want outcome %s answer %q error %q and %d interleaved", tc.name, d, tc.outcome, tc.answer, tc.failure, tc.interleave)
		}
		if tc.err == nil && res.Text != tc.answer {
			t.Errorf("%s: text = %q; want %q", tc.name, res.Text, tc.answer)
		}
	}
	for _, bad := range []struct {
		args string
		want string
	}{
		{`{"to":"gamma","message":"x"}`, "ask: the chat is not running"},
		{`{"to":"alpha","message":"x"}`, "ask: a chat may not ask itself"},
		{`{"to":"beta","message":""}`, "ask: message is empty"},
		{`{"to":"beta","message":"x","timeout":-1}`, "ask: timeout and settle are seconds, not negative"},
	} {
		if _, err := run(t, reg, &alpha, "ask", bad.args); err == nil || err.Error() != bad.want {
			t.Errorf("ask %s: error %v; want %q", bad.args, err, bad.want)
		}
	}
	// A chat that ends during the wait is its own outcome, handed back with the result.
	left, _ := reg.Claim(ctx, chats["beta"].ChatID, registry.ByHook) // the never delivered one
	for _, m := range left {
		reg.Delivered(ctx, m.ID)
	}
	receiver(t, reg, func([]registry.Message) {
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "codex", SessionID: "s-beta", Source: "exit"}); err != nil {
			t.Error(err)
		}
	})
	res, err := run(t, reg, &alpha, "ask", `{"to":"beta","message":"q7","settle":0}`)
	d, ok := res.Data.(askData)
	var partial *PartialError
	if !errors.Is(err, ErrNotRunning) || !errors.As(err, &partial) || !ok || d.Outcome != "ended" || d.To != "beta" {
		t.Fatalf("ask of a chat that ends = %+v, %v; want outcome ended and ErrNotRunning", res.Data, err)
	}
}

// ask tells what the chat did for this answer: its tool calls and entries from
// the question on, each handed to the progress reader as it comes.
func TestAskFactsAndProgress(t *testing.T) {
	reg, chats := fleet(t)
	alpha := chats["alpha"]
	path := filepath.Join(t.TempDir(), "rollout-2026-01-02T03-04-05-bbbbbbbb-1111-2222-3333-444444444444.jsonl")
	add := func(lines ...string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		for _, l := range lines {
			if _, err := f.WriteString(l + "\n"); err != nil {
				t.Error(err)
			}
		}
	}
	said := func(role, kind, text string) string {
		return `{"type":"response_item","timestamp":"2026-01-02T03:04:08Z","payload":{"type":"message","role":"` + role + `","content":[{"type":"` + kind + `","text":"` + text + `"}]}}`
	}
	add(`{"type":"session_meta","payload":{"id":"s-beta","cwd":"/work/two","source":"cli"}}`, said("user", "input_text", "an earlier question"), said("assistant", "output_text", "an earlier answer"))
	if _, err := reg.Record(context.Background(), registry.Event{Kind: registry.Refresh, Engine: "codex", SessionID: "s-beta", TranscriptPath: path}); err != nil {
		t.Fatal(err)
	}
	receiver(t, reg, func([]registry.Message) {
		add(said("user", "input_text", "how many"), `{"type":"response_item","timestamp":"2026-01-02T03:04:09Z","payload":{"type":"function_call","name":"shell","arguments":"{}"}}`, said("assistant", "output_text", "four"))
		betaStop(reg, "four", "")
	})
	var seen []string
	res, err := Run(WithProgress(context.Background(), func(line string) { seen = append(seen, line) }), reg, &alpha, "ask", json.RawMessage(`{"to":"beta","message":"how many","settle":0}`))
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(askData)
	want := []string{"U how many", "T shell|{}", "A four"}
	if !slices.Equal(d.Trace, want) || !slices.Equal(seen, want) || d.Tools != 1 || d.Engine != "codex" || d.State != "idle" || d.WaitedSeconds <= 0 || d.WaitedSeconds > 60 || d.TraceError != "" {
		t.Errorf("ask = %+v, progress %q; want %q in both, 1 tool, codex idle", d, seen, want)
	}
	raw, err := json.Marshal(d)
	var flat map[string]any
	if err := errors.Join(err, json.Unmarshal(raw, &flat)); err != nil || flat["answer"] != "four" || flat["tools"] != 1.0 || flat["to"] != "beta" {
		t.Errorf("ask --json = %s, %v; want one flat object", raw, err)
	}
}

// fakeOneshot puts a claude on PATH that keeps its stdin in the returned file
// and answers "SAID".
func fakeOneshot(t *testing.T) string {
	t.Helper()
	bin, out := t.TempDir(), filepath.Join(t.TempDir(), "stdin")
	if err := testjail.WriteExecutable(filepath.Join(bin, "claude"), []byte("#!/bin/sh\ncat > '"+out+"'\necho '{\"result\":\"SAID\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return out
}

func TestStatusSummaryAndAsk(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	withFakes(t, &fakeTerminal{})
	fixture, err := filepath.Abs("../transcript/testdata/claude/projects/-work-demo/aaaaaaaa-1111-2222-3333-444444444444.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "aaaaaaaa-1111-2222-3333-444444444444", Name: "saver", NameSource: "user", Directory: "/work/demo", TranscriptPath: fixture, At: t0})
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "saver.jsonl")
	if raw, err := os.ReadFile(fixture); err != nil || os.WriteFile(copied, raw, 0o600) != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: chat.SessionID, TranscriptPath: copied}); err != nil {
		t.Fatal(err)
	}
	stdin := fakeOneshot(t)
	read := func() string { b, _ := os.ReadFile(stdin); return string(b) }
	entries := "user: Please sketch the harbour lighthouse plan\n\nassistant: Drafting the lighthouse plan now\n\ntool Write: {\"file_path\":\"plan.md\",\"content\":\"a < b\"}\n\nuser: Now add a \"foghorn\" section\n\n"

	res, err := run(t, reg, nil, "status", `{"chat":"saver","summary":true}`)
	if d := res.Data.(statusData); err != nil || d.Summary != "SAID" || d.Ask != "" {
		t.Fatalf("status summary = %+v, %v; want summary SAID", d, err)
	}
	wantSummary := "Summarize this exchange in <= 40 words: what was asked, what was delivered or is still in flight.\n\nLast prompt: \n\nLast answer: \n\nLast entries:\n" + entries
	if got := read(); got != wantSummary {
		t.Errorf("summary prompt = %q; want %q", got, wantSummary)
	}

	// A summary is kept until the transcript grows or another writer is asked for.
	summary := func(args string, ran, cached bool) {
		t.Helper()
		os.Remove(stdin)
		res, err := run(t, reg, nil, "status", args)
		if err != nil {
			t.Fatal(err)
		}
		d := res.Data.(statusData)
		if ranNow := read() != ""; ranNow != ran || d.SummaryCached != cached || d.Summary != "SAID" || !strings.HasSuffix(res.Text, "\nsummary: SAID") {
			t.Errorf("status %s: writer ran %v, cached %v, %q; want ran %v, cached %v", args, ranNow, d.SummaryCached, d.Summary, ran, cached)
		}
	}
	summary(`{"chat":"saver","summary":true}`, false, true)
	summary(`{"chat":"saver","summary":true,"model":"other"}`, true, false)
	summary(`{"chat":"saver","summary":true}`, true, false)
	f, err := os.OpenFile(copied, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"type":"user","timestamp":"2026-01-02T03:05:00Z","message":{"role":"user","content":"And a jetty"}}` + "\n")
	f.Close()
	summary(`{"chat":"saver","summary":true}`, true, false)
	summary(`{"chat":"saver","summary":true}`, false, true)
	if res, err := run(t, reg, nil, "status", `{"chat":"saver"}`); err != nil || res.Data.(statusData).SummaryCached || res.Data.(statusData).Summary != "" {
		t.Errorf("status without summary = %+v, %v; want none", res.Data, err)
	}

	// ask reads the live screen, which only a chat in a terminal has.
	if _, err := run(t, reg, nil, "status", `{"chat":"saver","ask":true}`); err == nil || !errors.Is(err, terminal.ErrNoTerminal) {
		t.Errorf("status ask without a terminal: error %v; want the no-terminal error", err)
	}
	ref, host := "fake:1", registry.HostingPane
	if _, err := reg.Set(ctx, chat.ChatID, registry.Patch{Terminal: &ref, Hosting: &host}); err != nil {
		t.Fatal(err)
	}
	res, err = run(t, reg, nil, "status", `{"chat":"saver","ask":true}`)
	if d := res.Data.(statusData); err != nil || d.Ask != "SAID" || d.Summary != "" {
		t.Fatalf("status ask = %+v, %v; want ask SAID", d, err)
	}
	wantAsk := "State this chat's CURRENT status in <= 40 words: what it is doing right now, and whether it is working, waiting on input, blocked, finished, or errored. Ground the answer in the live pane capture; use the last human exchange only as background context.\n\nLast prompt: \n\nLive pane capture:\nscreen of fake:1"
	if got := read(); got != wantAsk {
		t.Errorf("ask prompt = %q; want %q", got, wantAsk)
	}
}

func TestScheduleSetListRemove(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	alpha := chats["alpha"]
	res, err := run(t, reg, &alpha, "schedule", `{"action":"set","every":"2h","prompt":"check in"}`)
	row, ok := res.Data.(scheduleRow)
	if err != nil || !ok || row.To != "alpha" || row.Every != "2h0m0s" || row.Body != "check in" {
		t.Fatalf("schedule set = %+v, %v; want alpha every 2h0m0s", res.Data, err)
	}
	// Each row names its target by stable id beside the address, which can go dead.
	toChat := func(data any) string {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		var named struct {
			ToChat string `json:"to_chat"`
		}
		if err := json.Unmarshal(raw, &named); err != nil {
			t.Fatal(err)
		}
		return named.ToChat
	}
	if got := toChat(res.Data); got != alpha.ChatID {
		t.Errorf("schedule set to_chat = %q; want %q", got, alpha.ChatID)
	}
	named, err := run(t, reg, nil, "schedule", `{"action":"set","in":"1h","prompt":"later","chat":"beta"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := toChat(named.Data); got != chats["beta"].ChatID {
		t.Errorf("schedule set of a named chat to_chat = %q; want %q", got, chats["beta"].ChatID)
	}
	all, err := reg.Schedules(ctx, false)
	if err != nil || len(all) != 2 || all[1].EveryMS != 7200000 || all[1].ToChat != alpha.ChatID || all[1].FromChat != alpha.ChatID || all[0].EveryMS != 0 || all[0].ToChat != chats["beta"].ChatID {
		t.Fatalf("schedules = %+v, %v; want beta once, then alpha every 7200000 ms", all, err)
	}
	listed, err := run(t, reg, nil, "schedule", `{"action":"ls"}`)
	if rows := listed.Data.([]scheduleRow); err != nil || len(rows) != 2 || rows[1].ID != all[1].ID || rows[0].To != "beta" {
		t.Fatalf("schedule ls = %+v, %v", listed.Data, err)
	}
	for i, want := range []string{chats["beta"].ChatID, alpha.ChatID} {
		if got := toChat(listed.Data.([]scheduleRow)[i]); got != want {
			t.Errorf("schedule ls row %d to_chat = %q; want %q", i, got, want)
		}
	}

	// A due schedule becomes mail the next verb that sends or reads mail.
	if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: chats["beta"].ChatID, Body: "overdue", NextAt: time.Now().Add(-time.Minute).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	// Fired, it is listed only where ls is asked for the fired ones.
	for args, want := range map[string]int{`{"action":"ls"}`: 2, `{"action":"ls","fired":true}`: 3} {
		listed, err := run(t, reg, nil, "schedule", args)
		if rows := listed.Data.([]scheduleRow); err != nil || len(rows) != want || want == 3 && (rows[0].Next != "-" || rows[0].LastAt == "") {
			t.Fatalf("schedule %s = %+v, %v; want %d rows", args, listed.Data, err, want)
		}
	}
	// ls tells when a schedule last fired and why that message still waits.
	if _, err := reg.AddSchedule(ctx, registry.Schedule{ToChat: chats["gamma"].ChatID, Body: "often", NextAt: time.Now().Add(-time.Minute).UnixMilli(), EveryMS: 3_600_000}); err != nil {
		t.Fatal(err)
	}
	if err := FireDue(ctx, reg); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"", "no way in"} {
		if err := reg.NotePending(ctx, chats["gamma"].ChatID, reason); err != nil {
			t.Fatal(err)
		}
		listed, err := run(t, reg, nil, "schedule", `{"action":"ls"}`)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range listed.Data.([]scheduleRow) {
			if fired := r.Body == "often"; (r.LastAt != "") != fired || fired && r.LastError != reason {
				t.Errorf("schedule %q last fired %q, error %q; want fired %v, error %q", r.Body, r.LastAt, r.LastError, fired, reason)
			}
		}
	}
	msgs, err := reg.Claim(ctx, chats["beta"].ChatID, registry.ByHook)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "overdue" || msgs[0].FromLabel != "schedule #3" {
		t.Fatalf("fired mail = %+v, %v; want one overdue row from schedule #3", msgs, err)
	}

	if _, err := run(t, reg, nil, "schedule", `{"action":"rm","id":`+jsonInt(all[1].ID)+`}`); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct{ args, want string }{
		{`{"action":"rm","id":999}`, "remove schedule 999: no such schedule"},
		{`{"action":"rm"}`, "schedule: rm needs the schedule's id"},
		{`{"action":"set","prompt":"x","chat":"beta"}`, "schedule: give one of every, in or at"},
		{`{"action":"set","in":"1h","at":"23:59","prompt":"x","chat":"beta"}`, "schedule: give one of every, in or at"},
		{`{"action":"set","every":"1h","in":"1h","at":"23:59","prompt":"x","chat":"beta"}`, "schedule: give one of every, in or at"},
		{`{"action":"set","every":"1h","chat":"beta"}`, "schedule: prompt is empty"},
		{`{"action":"set","every":"1h","prompt":"x"}`, "schedule: chat is required (a shell is not a chat)"},
		{`{"action":"set","every":"500ms","prompt":"x","chat":"beta"}`, `schedule: every: interval "500ms" is too short: minimum 1s`},
		{`{"action":"fly"}`, `schedule: action "fly" is not set, ls or rm`},
	} {
		if _, err := run(t, reg, nil, "schedule", bad.args); err == nil || err.Error() != bad.want {
			t.Errorf("schedule %s: error %v; want %q", bad.args, err, bad.want)
		}
	}
}

// Beside every, in or at says when the first fire is; the interval follows it.
func TestARepeatingScheduleTakesItsFirstFire(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	withFakes(t, nil)
	soon := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	for _, args := range []string{
		`{"action":"set","every":"1h","prompt":"plain","chat":"beta"}`,
		`{"action":"set","every":"168h","in":"5m","prompt":"in","chat":"beta"}`,
		`{"action":"set","every":"168h","at":"` + soon.Format(time.RFC3339) + `","prompt":"at","chat":"beta"}`,
	} {
		if _, err := run(t, reg, nil, "schedule", args); err != nil {
			t.Fatalf("schedule %s: %v", args, err)
		}
	}
	all, err := reg.Schedules(ctx, false)
	if err != nil || len(all) != 3 {
		t.Fatalf("schedules = %+v, %v; want three", all, err)
	}
	for _, s := range all {
		first := time.Until(time.UnixMilli(s.NextAt)).Round(time.Minute)
		switch s.Body {
		case "plain":
			if s.EveryMS != 3_600_000 || first != time.Hour {
				t.Errorf("every alone = every %d ms, first in %s; want one interval out", s.EveryMS, first)
			}
		case "in":
			if s.EveryMS != 7*24*3_600_000 || first != 5*time.Minute {
				t.Errorf("every with in = every %d ms, first in %s; want first in 5m", s.EveryMS, first)
			}
		case "at":
			if s.EveryMS != 7*24*3_600_000 || s.NextAt != soon.UnixMilli() {
				t.Errorf("every with at = every %d ms, next %d; want %d", s.EveryMS, s.NextAt, soon.UnixMilli())
			}
		}
	}
}
