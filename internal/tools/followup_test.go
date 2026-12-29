package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// ask returns the answer of the turn that took its message: a person's own
// prompt after it ends the wait, a chat going on by itself does not.
func TestAskAfterTheAnswer(t *testing.T) {
	stamp := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	claudeUser := func(kind, text string) string {
		return `{"type":"user","timestamp":"` + stamp() + `","origin":{"kind":"` + kind + `"},"message":{"content":"` + text + `"}}`
	}
	claudeSaid := func(text string) string {
		return `{"type":"assistant","timestamp":"` + stamp() + `","message":{"stop_reason":"end_turn","content":[{"type":"text","text":"` + text + `"}]}}`
	}
	claudeError := func(text string) string {
		return `{"type":"assistant","timestamp":"` + stamp() + `","isApiErrorMessage":true,"message":{"stop_reason":"stop_sequence","content":[{"type":"text","text":"` + text + `"}]}}`
	}
	codexUser := func(from, text string) string {
		return `{"type":"response_item","timestamp":"` + stamp() + `","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}],"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"provenance":{"type":"` + from + `"}}]}}}`
	}
	codexDone := func(text string) string {
		return `{"type":"event_msg","timestamp":"` + stamp() + `","payload":{"type":"task_complete","last_agent_message":"` + text + `"}}`
	}
	type turn struct {
		lines  func() []string
		events []registry.Event
		pause  time.Duration // before it
	}
	prompt := registry.Event{Kind: registry.Prompt, Prompt: "p"}
	stop := func(answer string) registry.Event { return registry.Event{Kind: registry.Stop, Answer: answer} }
	lines := func(l ...func() string) func() []string {
		return func() []string {
			var out []string
			for _, f := range l {
				out = append(out, f())
			}
			return out
		}
	}
	at := func(f func(...string) string, a ...string) func() string { return func() string { return f(a...) } }
	cu := func(a ...string) string { return claudeUser(a[0], a[1]) }
	cs := func(a ...string) string { return claudeSaid(a[0]) }
	ce := func(a ...string) string { return claudeError(a[0]) }
	xu := func(a ...string) string { return codexUser(a[0], a[1]) }
	xd := func(a ...string) string { return codexDone(a[0]) }
	const q1 = `q1\n\n— crosschat message from x` // as the row holds it
	asked := turn{lines: lines(at(cu, "peer", q1), at(cs, "a1")), events: []registry.Event{stop("a1")}}
	codexAsked := turn{lines: lines(at(xu, "user", q1), at(xd, "a1")), events: []registry.Event{stop("a1")}}
	const wait = 200 * time.Millisecond
	for _, row := range []struct {
		name, engine    string
		turns           []turn
		outcome, answer string
		err             error
	}{
		{"a queued prompt is answered inside the settle", "claude", []turn{asked,
			{pause: wait, lines: lines(at(cu, "human", "Reply READY"), at(cs, "READY")), events: []registry.Event{prompt, stop("READY")}}}, "answered", "a1", nil},
		{"a queued prompt is answered between two polls", "claude", []turn{asked,
			{lines: lines(at(cu, "human", "Reply READY"), at(cs, "READY")), events: []registry.Event{prompt, stop("READY")}}}, "answered", "a1", nil},
		{"a typed prompt still running", "claude", []turn{asked,
			{pause: wait, lines: lines(at(cu, "human", "more")), events: []registry.Event{prompt}}}, "answered", "a1", nil},
		{"a background task reports back", "claude", []turn{asked,
			{pause: wait, lines: lines(at(cu, "task-notification", "<task-notification>done"), at(cs, "second")), events: []registry.Event{prompt, stop("second")}}}, "answered", "second", nil},
		{"a sub-agent reports back", "claude", []turn{asked,
			{pause: wait, lines: lines(at(cu, "peer", "report"), at(cs, "second")), events: []registry.Event{prompt, stop("second")}}}, "answered", "second", nil},
		{"a person speaks after the report", "claude", []turn{asked,
			{pause: wait, lines: lines(at(cu, "task-notification", "<task-notification>done"), at(cs, "second"), at(cu, "human", "more"), at(cs, "third")), events: []registry.Event{prompt, stop("third")}}}, "answered", "second", nil},
		{"a person's turn ran before the message's", "claude", []turn{
			{lines: lines(at(cs, "old"), at(cu, "human", "mine"), at(cu, "peer", q1), at(cs, "a1")), events: []registry.Event{stop("a1")}}}, "answered", "a1", nil},
		{"the message's turn failed, then a person spoke", "claude", []turn{
			{lines: lines(at(cu, "peer", q1), at(ce, "API Error: overloaded")), events: []registry.Event{{Kind: registry.Stop, Error: "overloaded"}}},
			{pause: wait, lines: lines(at(cu, "human", "again"), at(cs, "READY")), events: []registry.Event{prompt, stop("READY")}}}, "turn_error", "", ErrAskTurnFailed},
		{"a busy turn's row quotes the message's words", "claude", []turn{
			{lines: lines(at(cu, "peer", "a tool result says q1"), at(cs, "old"), at(cu, "human", "mine"), at(cu, "peer", q1), at(cs, "a1")), events: []registry.Event{stop("a1")}}}, "answered", "a1", nil},
		{"a person interrupts the message's turn", "claude", []turn{
			{lines: lines(at(cu, "peer", q1), at(cu, "peer", "[Request interrupted by user]")), events: []registry.Event{stop("")}},
			{pause: wait, lines: lines(at(cu, "human", "instead"), at(cs, "READY")), events: []registry.Event{prompt, stop("READY")}}}, "turn_error", "", ErrAskTurnFailed},
		{"codex: the message's turn is aborted", "codex", []turn{
			{lines: lines(at(xu, "user", q1), func() string {
				return `{"type":"event_msg","timestamp":"` + stamp() + `","payload":{"type":"turn_aborted"}}`
			}), events: []registry.Event{stop("")}},
			{pause: wait, lines: lines(at(xu, "user", "instead"), at(xd, "READY")), events: []registry.Event{prompt, stop("READY")}}}, "turn_error", "", ErrAskTurnFailed},
		{"codex: a person's prompt", "codex", []turn{codexAsked,
			{pause: wait, lines: lines(at(xu, "user", "more"), at(xd, "READY")), events: []registry.Event{prompt, stop("READY")}}}, "answered", "a1", nil},
		{"codex: a person steers the message's turn", "codex", []turn{
			{lines: lines(at(xu, "user", q1), at(xu, "user", "also this"), at(xd, "a1")), events: []registry.Event{stop("a1")}}}, "answered", "a1", nil},
		{"codex: another chat's message typed in keeps the later answer", "codex", []turn{codexAsked,
			{pause: wait, lines: lines(at(xu, "user", "hi\\n\\n— crosschat message from x"), at(xd, "second")), events: []registry.Event{prompt, stop("second")}}}, "answered", "second", nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			reg, chats := fleet(t)
			withFakes(t, nil)
			session := map[string]string{"claude": "s-alpha", "codex": "s-beta"}[row.engine]
			target, caller := chats["alpha"], chats["beta"]
			if row.engine == "codex" {
				target, caller = caller, target
			}
			path := filepath.Join(t.TempDir(), "rollout-2026-01-02T03-04-05-bbbbbbbb-1111-2222-3333-444444444444.jsonl")
			write := func(l []string) {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				for _, line := range l {
					if _, err := f.WriteString(line + "\n"); err != nil {
						t.Error(err)
					}
				}
			}
			write(nil)
			record := func(e registry.Event) {
				e.Engine, e.SessionID = row.engine, session
				if _, err := reg.Record(ctx, e); err != nil {
					t.Error(err)
				}
			}
			record(registry.Event{Kind: registry.Refresh, TranscriptPath: path})
			done := make(chan struct{})
			go func() { // the chat's own process
				defer close(done)
				for i := 0; i < 1000; i++ {
					msgs, err := reg.Claim(ctx, target.ChatID, registry.ByWake)
					if err != nil || len(msgs) == 0 {
						time.Sleep(2 * time.Millisecond)
						continue
					}
					for _, m := range msgs {
						reg.Delivered(ctx, m.ID)
					}
					time.Sleep(10 * time.Millisecond) // the answer comes after the delivery's millisecond
					// All of a turn's rows are there before the registry hears of it.
					for _, turn := range row.turns {
						time.Sleep(turn.pause)
						write(turn.lines())
						for _, e := range turn.events {
							time.Sleep(2 * time.Millisecond)
							record(e)
						}
					}
					return
				}
			}()
			res, err := run(t, reg, &caller, "ask", `{"to":"`+target.Name+`","message":"q1","settle":1,"timeout":20}`)
			<-done
			if !errors.Is(err, row.err) {
				t.Fatalf("ask: error = %v; want %v", err, row.err)
			}
			d := res.Data.(askData)
			if d.Outcome != row.outcome || d.Answer != row.answer || d.TraceError != "" {
				raw, _ := json.Marshal(d)
				t.Errorf("ask = %s; want outcome %s, answer %q", raw, row.outcome, row.answer)
			}
		})
	}
}

// unread fails its first read and then holds entries.
type unread struct {
	reads   int
	entries []transcript.Entry
}

func (u *unread) Entries(from int) ([]transcript.Entry, int, error) {
	if u.reads++; u.reads == 1 {
		return nil, 0, errors.New("busy")
	}
	return u.entries[from:], len(u.entries), nil
}

func TestAnUnreadFirstLookKeepsWhatCameAfter(t *testing.T) {
	began := time.Now()
	src := &unread{entries: []transcript.Entry{{Text: "before", At: began.Add(-time.Hour)}, {Text: "after", At: began.Add(time.Hour)}}}
	c := registry.Chat{SessionID: "s", Engine: "claude"}
	log := &turnLog{marksOnly: true, began: began, session: "s", source: func(registry.Chat) (transcript.Source, error) { return src, nil }}
	log.skip(c)
	log.read(c)
	if len(log.said) != 1 || log.said[0].Text != "after" {
		t.Errorf("after a failed first look the log holds %+v; want the later entry alone", log.said)
	}
}
