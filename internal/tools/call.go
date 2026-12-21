package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Polls of call; tests shorten them.
var (
	deliveryWait = 5 * time.Second
	deliveryPoll = 100 * time.Millisecond
	answerPoll   = 500 * time.Millisecond
)

// MaxWait is the longest call may wait for an answer, in seconds.
const MaxWait = 600

// callData is call's structured result.
type callData struct {
	MessageID int64  `json:"message_id"`
	To        string `json:"to"`
	ToState   string `json:"to_state"`
	Delivery  string `json:"delivery"` // delivered | queued
	Reason    string `json:"reason,omitempty"`
	Answered  bool   `json:"answered,omitempty"`
	Answer    string `json:"answer,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
}

func call(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		To      string `json:"to"`
		Message string `json:"message"`
		Wait    int    `json:"wait"`
	}
	if err := decode("call", args, &a); err != nil {
		return Result{}, err
	}
	if a.Message == "" {
		return Result{}, errors.New("call: message is empty")
	}
	if a.Wait < 0 || a.Wait > MaxWait {
		return Result{}, fmt.Errorf("call: wait %d is outside 0 to %d seconds", a.Wait, MaxWait)
	}
	to, err := address.Resolve(ctx, reg, a.To)
	if err != nil {
		return Result{}, err
	}
	if caller != nil && caller.ChatID == to.ChatID {
		return Result{}, errors.New("call: a chat may not call itself")
	}
	label, err := fromLabel(ctx, reg, caller)
	if err != nil {
		return Result{}, err
	}
	toAddress, err := address.Of(ctx, reg, to)
	if err != nil {
		return Result{}, err
	}
	start := time.Now()
	id, err := reg.Send(ctx, to, caller, label, a.Message, a.Wait > 0)
	if err != nil {
		return Result{}, err
	}
	d := callData{MessageID: id, To: toAddress, ToState: to.State, Delivery: "queued"}
	if !to.Running() {
		d.Reason = "the receiver is not running; it gets the message when it is resumed"
		return callResult(d), nil
	}
	limit := deliveryWait
	if w := time.Duration(a.Wait) * time.Second; w > limit {
		limit = w
	}
	m, err := pollDelivery(ctx, reg, id, start.Add(limit))
	if err != nil {
		return Result{}, err
	}
	if m.DeliveredAt == 0 {
		d.Reason = "the receiver is running and has not picked it up yet"
		if m.FailedReason != "" {
			d.Reason += " (last attempt: " + m.FailedReason + ")"
		}
		d.TimedOut = a.Wait > 0
		return callResult(d), nil
	}
	d.Delivery = "delivered"
	if a.Wait == 0 {
		return callResult(d), nil
	}
	c, answered, err := pollAnswer(ctx, reg, to.ChatID, m.DeliveredAt, start.Add(time.Duration(a.Wait)*time.Second))
	if err != nil {
		return Result{}, err
	}
	d.ToState = c.State
	if answered {
		d.Answered, d.Answer = true, c.LastAnswer
	} else {
		d.TimedOut = true
	}
	return callResult(d), nil
}

// fromLabel is the reply address frozen into a message: the caller's
// address, or for a shell the user running it.
func fromLabel(ctx context.Context, reg *registry.Registry, caller *registry.Chat) (string, error) {
	if caller != nil {
		return address.Of(ctx, reg, *caller)
	}
	if user := os.Getenv("USER"); user != "" {
		return user, nil
	}
	return "unknown user", nil
}

// pollDelivery reads message id until it is delivered or deadline passes.
func pollDelivery(ctx context.Context, reg *registry.Registry, id int64, deadline time.Time) (registry.Message, error) {
	for {
		m, err := reg.Message(ctx, id)
		if err != nil || m.DeliveredAt != 0 || !time.Now().Before(deadline) {
			return m, err
		}
		if err := sleep(ctx, deliveryPoll); err != nil {
			return m, err
		}
	}
}

// pollAnswer reads chat chatID until it answered after deliveredAt and is
// idle, or deadline passes.
func pollAnswer(ctx context.Context, reg *registry.Registry, chatID string, deliveredAt int64, deadline time.Time) (registry.Chat, bool, error) {
	for {
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return c, false, err
		}
		if c.LastAnswerAt > deliveredAt && c.State == registry.StateIdle {
			return c, true, nil
		}
		if !time.Now().Before(deadline) || !c.Running() {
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
