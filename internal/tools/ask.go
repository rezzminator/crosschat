package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/worker"
)

// What ask ends with when it did not simply get its answer; the command line
// maps each to its exit code (spec section 14).
var (
	ErrAskTimeout     = errors.New("the answer did not come in time; the message was delivered and the chat is still working")
	ErrAskUndelivered = errors.New("the message was not delivered")
	ErrAskSuperseded  = errors.New("another message reached the chat during the wait; the answer may belong to it")
	ErrAskTurnFailed  = errors.New("the turn ended in an error")
)

// Defaults of ask, in seconds.
const (
	AskTimeout = 600
	AskSettle  = 3
)

// askData is ask's structured result.
type askData struct {
	MessageID   int64   `json:"message_id"`
	To          string  `json:"to"`
	Outcome     string  `json:"outcome"` // answered | superseded | timeout | undelivered | turn_error
	Answer      string  `json:"answer,omitempty"`
	Error       string  `json:"error,omitempty"`
	Interleaved []int64 `json:"interleaved,omitempty"` // other messages delivered to the chat during the wait
}

// ask sends a message and waits for the answer of the turn that took it.
func ask(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		To      string `json:"to"`
		Message string `json:"message"`
		Timeout *int   `json:"timeout"`
		Settle  *int   `json:"settle"`
		Now     bool   `json:"now"`
	}
	if err := decode("ask", args, &a); err != nil {
		return Result{}, err
	}
	timeout, settle := AskTimeout, AskSettle
	if a.Timeout != nil {
		timeout = *a.Timeout
	}
	if a.Settle != nil {
		settle = *a.Settle
	}
	if a.Message == "" {
		return Result{}, errors.New("ask: message is empty")
	}
	if timeout < 0 || settle < 0 {
		return Result{}, errors.New("ask: timeout and settle are seconds, not negative")
	}
	if err := FireDue(ctx, reg); err != nil {
		return Result{}, err
	}
	to, err := address.Resolve(ctx, reg, a.To)
	if err != nil {
		return Result{}, err
	}
	if caller != nil && caller.ChatID == to.ChatID {
		return Result{}, errors.New("ask: a chat may not ask itself")
	}
	if !to.Running() {
		return Result{}, fmt.Errorf("ask: %w", ErrNotRunning)
	}
	label, err := fromLabel(ctx, reg, caller)
	if err != nil {
		return Result{}, err
	}
	toAddress, err := address.Of(ctx, reg, to)
	if err != nil {
		return Result{}, err
	}
	var deadline time.Time // zero: no timeout
	if timeout > 0 {
		deadline = time.Now().Add(time.Duration(timeout) * time.Second)
	}
	id, err := reg.Post(ctx, registry.Mail{To: to, From: caller, FromLabel: label, Body: a.Message, AwaitsAnswer: true, Interrupt: a.Now})
	if err != nil {
		return Result{}, err
	}
	if err := worker.StartTurns(ctx, reg, to.ChatID); err != nil {
		return Result{}, fmt.Errorf("ask: message %d queued, but its turn did not start: %w", id, err)
	}
	d := askData{MessageID: id, To: toAddress}
	m, err := pollDeliveryUntil(ctx, reg, to.ChatID, id, deadline)
	if err != nil {
		return Result{}, err
	}
	if m.DeliveredAt == 0 {
		d.Outcome = "undelivered"
		if m.FailedReason != "" {
			d.Error = m.FailedReason
		}
		return askEnd(d, ErrAskUndelivered)
	}
	c, finished, err := pollSettled(ctx, reg, to.ChatID, m.DeliveredAt, time.Duration(settle)*time.Second, deadline)
	if err != nil {
		return Result{}, err
	}
	if !finished {
		d.Outcome = "timeout"
		if !c.Running() {
			return Result{}, fmt.Errorf("ask: message %d was delivered, then the chat ended: %w", id, ErrNotRunning)
		}
		return askEnd(d, ErrAskTimeout)
	}
	until := max(c.LastAnswerAt, c.LastErrorAt)
	between, err := reg.DeliveredBetween(ctx, to.ChatID, m.DeliveredAt, until, id)
	if err != nil {
		return Result{}, err
	}
	for _, o := range between {
		d.Interleaved = append(d.Interleaved, o.ID)
	}
	switch {
	case c.LastErrorAt > m.DeliveredAt && c.LastErrorAt >= c.LastAnswerAt:
		d.Outcome, d.Error = "turn_error", c.LastError
		return askEnd(d, ErrAskTurnFailed)
	case len(between) > 0:
		d.Outcome, d.Answer = "superseded", c.LastAnswer
		return askEnd(d, ErrAskSuperseded)
	}
	d.Outcome, d.Answer = "answered", c.LastAnswer
	return Result{Text: d.Answer, Data: d}, nil
}

// askEnd is the result of an ask that did not simply get its answer.
func askEnd(d askData, err error) (Result, error) {
	text := d.Answer
	if text == "" {
		text = d.Error
	}
	return Result{Data: d}, &PartialError{Text: text, Err: fmt.Errorf("ask: message %d to %q: %w", d.MessageID, d.To, err)}
}

// pollDeliveryUntil reads message id until it is delivered, chat chatID
// ends (undelivered then) or deadline passes; a zero deadline never passes.
func pollDeliveryUntil(ctx context.Context, reg *registry.Registry, chatID string, id int64, deadline time.Time) (registry.Message, error) {
	for {
		m, err := reg.Message(ctx, id)
		if err != nil || m.DeliveredAt != 0 || (!deadline.IsZero() && !time.Now().Before(deadline)) {
			return m, err
		}
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return m, err
		}
		if !c.Running() {
			return m, nil
		}
		if err := sleep(ctx, deliveryPoll); err != nil {
			return m, err
		}
	}
}

// pollSettled reads chat chatID until its turn after deliveredAt ended, with
// an answer or an error, and it then stayed idle and unchanged for settle; a
// follow-on turn inside the settle restarts it. It gives up at deadline (zero:
// never) or when the chat ends, with finished false.
func pollSettled(ctx context.Context, reg *registry.Registry, chatID string, deliveredAt int64, settle time.Duration, deadline time.Time) (registry.Chat, bool, error) {
	var since time.Time
	var seen [2]int64
	for {
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return c, false, err
		}
		done := c.State == registry.StateIdle && (c.LastAnswerAt > deliveredAt || c.LastErrorAt > deliveredAt)
		if !done {
			since = time.Time{}
		} else if now := time.Now(); since.IsZero() || seen != [2]int64{c.LastAnswerAt, c.LastErrorAt} {
			since, seen = now, [2]int64{c.LastAnswerAt, c.LastErrorAt}
		}
		if done && time.Since(since) >= settle {
			return c, true, nil
		}
		if !c.Running() {
			return c, false, nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			// the answer is in and the chat idle: the deadline cuts the settle short, never the answer
			return c, done, nil
		}
		if err := sleep(ctx, answerPoll); err != nil {
			return c, false, err
		}
	}
}
