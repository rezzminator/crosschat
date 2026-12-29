package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/envelope"
	"github.com/rezzminator/crosschat/internal/jsonlog"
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
	MessageID int64  `json:"message_id"`
	To        string `json:"to"`
	turnData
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
	if a.Message == "" {
		return Result{}, errors.New("ask: message is empty")
	}
	deadline, settle, err := waitFlags("ask", a.Timeout, a.Settle, AskTimeout)
	if err != nil {
		return Result{}, err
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
	if to, err = begun(ctx, reg, to); err != nil {
		return Result{}, err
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
	log := startLog(ctx, to)
	log.follow(to, envelope.Arrival(a.Message), true)
	id, err := reg.Post(ctx, registry.Mail{To: to, From: caller, FromLabel: label, Body: a.Message, AwaitsAnswer: true, Interrupt: a.Now})
	if err != nil {
		return Result{}, err
	}
	if err := worker.StartTurns(ctx, reg, to.ChatID); err != nil {
		return Result{}, fmt.Errorf("ask: message %d queued, but its turn did not start: %w", id, err)
	}
	why, stuck, unchecked := unreached(ctx, reg, to)
	if unchecked != nil { // the message is queued: the wait goes on and keeps its id
		jsonlog.Error("ask", "cannot tell whether crosschat reaches the chat", "chat", to.ChatID, "error", unchecked.Error())
	}
	if stuck {
		deadline = time.Now() // no waiting brings it in
	}
	d := askData{MessageID: id, To: toAddress}
	m, err := pollDeliveryUntil(ctx, reg, to.ChatID, id, deadline)
	if err != nil {
		return Result{}, err
	}
	if m.DeliveredAt == 0 {
		d.Outcome, d.Error = "undelivered", m.FailedReason
		if d.Error == "" && unchecked != nil {
			d.Error = "whether crosschat reaches the chat could not be checked: " + unchecked.Error()
		}
		if why != "" || firstHeld(m) {
			d.Error = "not delivered, the message waits: " + cmp.Or(m.FailedReason, why)
		}
		if to, err = reg.Get(ctx, to.ChatID); err != nil {
			return Result{}, err
		}
		log.into(&d.turnData, to)
		return askEnd(d, ErrAskUndelivered)
	}
	err = awaitTurn(ctx, reg, to.ChatID, m.DeliveredAt, id, settle, deadline, log, &d.turnData)
	switch {
	case err == nil:
		return Result{Text: d.Answer, Data: d}, nil
	case errors.Is(err, ErrNotRunning): // the result goes with it: outcome ended
		return Result{Data: d}, &PartialError{Text: d.Answer, Err: fmt.Errorf("ask: message %d was delivered, then the chat ended: %w", id, err)}
	case d.Outcome == "":
		return Result{}, err
	}
	return askEnd(d, err)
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
// ends (undelivered then), deadline passes (a zero one never does), it has
// waited heldGrace on a first prompt that cannot be typed, or every attempt to
// type that prompt failed.
func pollDeliveryUntil(ctx context.Context, reg *registry.Registry, chatID string, id int64, deadline time.Time) (registry.Message, error) {
	var heldSince time.Time
	for {
		m, err := reg.Message(ctx, id)
		if err == nil && firstHeld(m) {
			if heldSince.IsZero() {
				heldSince = time.Now()
			} else if time.Since(heldSince) >= heldGrace {
				return m, nil
			}
		}
		if err != nil || m.DeliveredAt != 0 || (!deadline.IsZero() && !time.Now().Before(deadline)) {
			return m, err
		}
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return m, err
		}
		if !c.Running() {
			return reg.Message(ctx, id) // it may have been taken just before the chat ended
		}
		if m.ClaimedAt == 0 && m.Attempts >= registry.WakeAttempts {
			if spent, err := engine.Unstarted(c); err != nil || spent {
				return m, err
			}
		}
		if err := sleep(ctx, deliveryPoll); err != nil {
			return m, err
		}
	}
}

// firstHeld reports whether m waits because its chat's first prompt cannot be typed.
func firstHeld(m registry.Message) bool {
	return m.DeliveredAt == 0 && m.ClaimedAt == 0 && strings.HasPrefix(m.FailedReason, engine.FirstPromptWaits)
}

// pollSettled reads chat chatID until its turn after deliveredAt ended, with
// an answer or an error, and it then stayed idle and unchanged for settle; a
// follow-on turn inside the settle restarts it. It gives up at deadline (zero:
// never) or when the chat ends, with finished false. each sees every read, and
// ends the wait, finished, by returning true.
func pollSettled(ctx context.Context, reg *registry.Registry, chatID string, deliveredAt int64, settle time.Duration, deadline time.Time, each func(registry.Chat) bool) (registry.Chat, bool, error) {
	var since time.Time
	var seen [2]int64
	for {
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return c, false, err
		}
		if each(c) {
			return c, true, nil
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
