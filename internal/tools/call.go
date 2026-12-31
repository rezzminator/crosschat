package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/link"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/worker"
)

// Polls of call; tests shorten them.
var (
	deliveryWait = 5 * time.Second
	deliveryPoll = 100 * time.Millisecond
	answerPoll   = 500 * time.Millisecond
)

// MaxWait is the longest call may wait for an answer, in seconds.
const MaxWait = 600

// callData is call's structured result for one receiver.
type callData struct {
	MessageID int64   `json:"message_id"`
	Then      []int64 `json:"then,omitempty"` // the later rows of --then, in order
	To        string  `json:"to"`
	ToState   string  `json:"to_state"`
	Delivery  string  `json:"delivery"` // delivered | queued
	Reason    string  `json:"reason,omitempty"`
	Answered  bool    `json:"answered,omitempty"`
	Answer    string  `json:"answer,omitempty"`
	TimedOut  bool    `json:"timed_out,omitempty"`
}

// callEach is call's result for several receivers: one entry each.
type callEach struct {
	Targets []callTarget `json:"targets"`
}

type callTarget struct {
	Target string    `json:"target"`
	Call   *callData `json:"call,omitempty"`
	Error  string    `json:"error,omitempty"`
}

// PartialError is a call to several receivers some of which did not take
// the message: Text is the full report, one line a receiver.
type PartialError struct {
	Text string
	Err  error
}

func (e *PartialError) Error() string { return e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }

type callArgs struct {
	To       string   `json:"to"`
	Targets  []string `json:"targets"`
	Message  string   `json:"message"`
	Then     []string `json:"then"`
	ForceNow bool     `json:"force_now"`
	Wait     int      `json:"wait"`
	Wake     bool     `json:"wake"`

	answerLater bool // message's: the answer is brought back once the turn ends
}

func call(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a callArgs
	if err := decode("call", args, &a); err != nil {
		return Result{}, err
	}
	if a.Message == "" {
		return Result{}, errors.New("call: message is empty")
	}
	if slices.Contains(a.Then, "") {
		return Result{}, errors.New("call: a then message is empty")
	}
	if a.Wait < 0 || a.Wait > MaxWait {
		return Result{}, fmt.Errorf("call: wait %d is outside 0 to %d seconds", a.Wait, MaxWait)
	}
	if (a.To == "") == (len(a.Targets) == 0) {
		return Result{}, errors.New("call: give to or targets, one of them")
	}
	if err := FireDue(ctx, reg); err != nil {
		return Result{}, err
	}
	label, err := fromLabel(ctx, reg, caller)
	if err != nil {
		return Result{}, err
	}
	if a.To != "" {
		d, err := callOne(ctx, reg, caller, label, a.To, a)
		if err != nil {
			return Result{}, err
		}
		return callResult(d), nil
	}
	each := callEach{Targets: make([]callTarget, len(a.Targets))}
	var wg sync.WaitGroup
	for i, t := range a.Targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			each.Targets[i].Target = t
			d, err := callOne(ctx, reg, caller, label, t, a)
			if err != nil {
				each.Targets[i].Error = err.Error()
				if d.MessageID != 0 {
					each.Targets[i].Call = &d // stored before the failure: a retry would send it twice
				}
				return
			}
			each.Targets[i].Call = &d
		}()
	}
	wg.Wait()
	var lines []string
	failed := 0
	for _, t := range each.Targets {
		if t.Error != "" {
			failed++
			if t.Call != nil {
				lines = append(lines, fmt.Sprintf("%s: queued as message %d, then failed: %s", t.Target, t.Call.MessageID, t.Error))
			} else {
				lines = append(lines, fmt.Sprintf("%s: not sent: %s", t.Target, t.Error))
			}
			continue
		}
		lines = append(lines, callResult(*t.Call).Text)
	}
	text := strings.Join(lines, "\n")
	if failed > 0 {
		return Result{Data: each}, &PartialError{Text: text, Err: fmt.Errorf("call: %d of %d receivers did not take the message", failed, len(each.Targets))}
	}
	return Result{Text: text, Data: each}, nil
}

// callOne sends the message and its then rows to one receiver and, with a
// wait, blocks for the answer to the last row. An error once the first row is
// stored comes with that row's id in MessageID.
func callOne(ctx context.Context, reg *registry.Registry, caller *registry.Chat, label, target string, a callArgs) (callData, error) {
	to, err := address.Resolve(ctx, reg, target)
	if err != nil {
		return callData{}, err
	}
	if caller != nil && caller.ChatID == to.ChatID {
		return callData{}, errors.New("call: a chat may not call itself")
	}
	toAddress, err := address.Of(ctx, reg, to)
	if err != nil {
		return callData{}, err
	}
	start := time.Now()
	bodies := append([]string{a.Message}, a.Then...)
	var ids []int64
	for i, body := range bodies {
		m := registry.Mail{To: to, From: caller, FromLabel: label, Body: body, AwaitsAnswer: (a.Wait > 0 || a.answerLater) && i == len(bodies)-1, Interrupt: a.ForceNow && i == 0, Wake: a.Wake}
		if i > 0 {
			m.AfterID = ids[i-1]
		}
		id, err := reg.Post(ctx, m)
		if err != nil {
			if len(ids) > 0 {
				return callData{MessageID: ids[0], Then: ids[1:]}, fmt.Errorf("call: messages %v queued, then message %d of %d not: %w", ids, i+1, len(bodies), err)
			}
			return callData{}, err
		}
		ids = append(ids, id)
	}
	id, last := ids[0], ids[len(ids)-1]
	var then []int64
	if len(ids) > 1 {
		then = ids[1:]
	}
	// A headless receiver has no resident process: its message starts a turn.
	d := callData{MessageID: id, Then: then, To: toAddress, ToState: to.State, Delivery: "queued"}
	if err := worker.StartTurns(ctx, reg, to.ChatID); err != nil {
		return d, fmt.Errorf("call: message %d queued, but its turn did not start: %w", id, err)
	}
	woken := false
	if !to.Running() {
		d.Reason = "the receiver is not running; it gets the message when it is resumed"
		started, wake := false, a.Wake && to.KilledAt == 0
		if wake {
			var err error
			if started, err = wakeClosed(ctx, reg, to.ChatID); err != nil {
				return d, fmt.Errorf("call: message %d queued, but its turn did not start: %w", id, err)
			}
		}
		resumed := false // opened by someone else since the look above
		if !started {
			c, err := reg.Get(ctx, to.ChatID)
			if err != nil && !wake { // queued all the same: a second send would bring it twice
				jsonlog.Error("call", "cannot tell whether the receiver was opened meanwhile", "chat", to.ChatID, "message", id, "error", err.Error())
				return d, nil
			}
			if err != nil {
				return d, err
			}
			if wake { // no turn of this call's: another's may be at it
				m, err := reg.Message(ctx, id)
				if err != nil {
					return d, err
				}
				started = runnerLive(c) || m.DeliveredAt != 0
			}
			// A pane chat in a waking turn runs for that turn only.
			waking := runnerLive(c) && c.Hosting != registry.HostingHeadless
			if resumed = !started && c.Running() && !waking; resumed {
				to, d.ToState, d.Reason = c, c.State, ""
			}
		}
		if started {
			woken, d.Reason = true, "the receiver is not running; one headless turn delivers it"
		}
		if !resumed && (!woken || a.Wait == 0) {
			return d, nil
		}
	}
	limit := deliveryWait
	if w := time.Duration(a.Wait) * time.Second; w > limit {
		limit = w
	}
	m, err := pollDelivery(ctx, reg, id, start.Add(limit), woken)
	if err != nil {
		return d, err
	}
	if m.DeliveredAt == 0 {
		if woken && m.FailedReason != "" {
			d.Reason = "the receiver's headless turn failed, the message waits: " + m.FailedReason
			return d, nil
		}
		if woken {
			d.TimedOut = true
			return d, nil
		}
		d.Reason = "the receiver is running and has not picked it up yet"
		why, _, err := unreached(ctx, reg, to)
		if why != "" || firstHeld(m) {
			d.Reason = "not delivered, the message waits: " + cmp.Or(m.FailedReason, why) // the joiner knows more
		} else if m.FailedReason != "" {
			d.Reason += " (last attempt: " + m.FailedReason + ")"
		}
		if err != nil { // the message is queued all the same
			d.Reason += fmt.Sprintf(" (whether crosschat reaches it could not be checked: %v)", err)
		}
		d.TimedOut = a.Wait > 0
		return d, nil
	}
	d.Delivery = "delivered"
	if woken {
		d.Reason = ""
	}
	if a.Wait == 0 {
		return d, nil
	}
	if last != id {
		// The later rows each wait for the one before to settle.
		if m, err = pollDelivery(ctx, reg, last, start.Add(time.Duration(a.Wait)*time.Second), false); err != nil {
			return d, err
		}
		if m.DeliveredAt == 0 {
			d.TimedOut = true
			return d, nil
		}
	}
	c, answered, err := pollAnswer(ctx, reg, to.ChatID, m.DeliveredAt, woken, start.Add(time.Duration(a.Wait)*time.Second))
	if err != nil {
		return d, err
	}
	d.ToState = c.State
	if answered {
		d.Answered, d.Answer = true, c.LastAnswer
	} else {
		d.TimedOut = true
	}
	return d, nil
}

// FireDue turns the schedules that came due into messages and starts the
// turns of the headless chats they reached; every verb that reads or sends
// mail calls it first, as there is no daemon to do it. A turn that does not
// start is logged, not returned: its message is stored and the next pass
// retries it, and one chat's fault never blocks the verb in hand.
func FireDue(ctx context.Context, reg *registry.Registry) error {
	chats, err := reg.FireDue(ctx, time.Now())
	if err != nil {
		return err
	}
	if err := worker.StartTurns(ctx, reg, chats...); err != nil {
		jsonlog.Error("schedule", "a fired schedule's turn did not start", "chats", strings.Join(chats, ","), "error", err.Error())
	}
	if _, err := wakeClosed(ctx, reg); err != nil {
		jsonlog.Error("schedule", "a closed chat's turn did not start", "error", err.Error())
	}
	if err := ensureScheduleRunner(ctx, reg); err != nil {
		jsonlog.Error("schedule", "the schedule runner did not start", "error", err.Error())
	}
	return nil
}

// wakeClosed starts a headless turn for each closed chat of chatIDs (none:
// every chat) holding mail that asked to wake it; started says whether there
// was one.
func wakeClosed(ctx context.Context, reg *registry.Registry, chatIDs ...string) (started bool, _ error) {
	chats, err := reg.WakeDue(ctx, chatIDs...)
	if err != nil {
		return false, err
	}
	var errs error
	for _, c := range chats {
		errs = errors.Join(errs, startWorker(ctx, "turn", "--chat", c.ChatID))
	}
	return len(chats) > 0, errs
}

// fromLabel is the reply address frozen into a message: the caller's
// address, or for a shell the user running it.
func fromLabel(ctx context.Context, reg *registry.Registry, caller *registry.Chat) (string, error) {
	if caller != nil {
		return address.Of(ctx, reg, *caller)
	}
	if v, ok := link.ReplyVia(ctx); ok {
		return v, nil
	}
	if user := os.Getenv("USER"); user != "" {
		return user, nil
	}
	return "unknown user", nil
}

// pollDelivery reads message id until it is delivered or deadline passes.
// With woken it also stops at a failed attempt: the one turn started for the
// message is over then.
func pollDelivery(ctx context.Context, reg *registry.Registry, id int64, deadline time.Time, woken bool) (registry.Message, error) {
	pause := deliveryPoll / 32 // a waker at rest has it within a few ms
	for {
		m, err := reg.Message(ctx, id)
		if err != nil || m.DeliveredAt != 0 || woken && m.FailedReason != "" || !time.Now().Before(deadline) {
			return m, err
		}
		pause = min(2*pause, deliveryPoll)
		if err := sleep(ctx, pause); err != nil {
			return m, err
		}
	}
}

// pollAnswer reads chat chatID until it answered after deliveredAt and is
// idle, or deadline passes. A woken chat is closed before its turn starts and
// again after it, so being closed ends its wait only once that turn failed.
func pollAnswer(ctx context.Context, reg *registry.Registry, chatID string, deliveredAt int64, woken bool, deadline time.Time) (registry.Chat, bool, error) {
	for {
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return c, false, err
		}
		if c.LastAnswerAt > deliveredAt && (c.State == registry.StateIdle || woken && !c.Running()) {
			return c, true, nil
		}
		if !time.Now().Before(deadline) || !c.Running() && (!woken || c.LastErrorAt >= deliveredAt) {
			return c, false, nil
		}
		if err := sleep(ctx, answerPoll); err != nil {
			return c, false, err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func callResult(d callData) Result {
	text := fmt.Sprintf("message %d to %q (%s): %s", d.MessageID, d.To, d.ToState, d.Delivery)
	if d.Reason != "" {
		text += ": " + d.Reason
	}
	switch {
	case d.Answered:
		text += "\n\n" + d.Answer
	case d.TimedOut:
		text += fmt.Sprintf("\ntimed out waiting for the answer; %q is %s", d.To, d.ToState)
	}
	return Result{Text: text, Data: d}
}
