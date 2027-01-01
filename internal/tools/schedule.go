package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/schedule"
)

// scheduleRow is one schedule as ls shows it.
type scheduleRow struct {
	ID     int64  `json:"schedule_id"`
	To     string `json:"to"`
	ToChat string `json:"to_chat"` // the chat's stable id; To can go dead
	// Why To is the chat's id: its address cannot be told.
	ToError string `json:"to_error,omitempty"`
	Next    string `json:"next"`
	Every   string `json:"every,omitempty"`
	Body    string `json:"body"`
	// The last time it fired, and why that message is not delivered.
	LastAt    string `json:"last_at,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Wake      bool   `json:"wake,omitempty"`
}

// scheduleTool arms, lists or removes a message a chat gets later: the rows
// FireDue turns into mail.
func scheduleTool(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Action string `json:"action"` // set | ls | rm
		Chat   string `json:"chat"`
		Every  string `json:"every"`
		In     string `json:"in"`
		At     string `json:"at"`
		Prompt string `json:"prompt"`
		ID     int64  `json:"id"`
		Wake   bool   `json:"wake"`
		Fired  bool   `json:"fired"` // ls also shows the once schedules that fired
	}
	if err := decode("schedule", args, &a); err != nil {
		return Result{}, err
	}
	if err := FireDue(ctx, reg); err != nil {
		return Result{}, err
	}
	switch a.Action {
	case "set":
		return scheduleSet(ctx, reg, caller, a.Chat, a.Every, a.In, a.At, a.Prompt, a.Wake)
	case "ls":
		return scheduleList(ctx, reg, a.Fired)
	case "rm":
		if a.ID <= 0 {
			return Result{}, errors.New("schedule: rm needs the schedule's id")
		}
		if err := reg.RemoveSchedule(ctx, a.ID); err != nil {
			return Result{}, err
		}
		return Result{Text: fmt.Sprintf("removed schedule %d", a.ID), Data: map[string]any{"schedule_id": a.ID}}, nil
	}
	return Result{}, fmt.Errorf("schedule: action %q is not set, ls or rm", a.Action)
}

func scheduleSet(ctx context.Context, reg *registry.Registry, caller *registry.Chat, chat, every, in, at, prompt string, wake bool) (Result, error) {
	// Beside every, in or at says when the first fire is.
	if in != "" && at != "" {
		return Result{}, errors.New("schedule: use either --in or --at for the first message, not both")
	}
	if every == "" && in == "" && at == "" {
		return Result{}, errors.New("schedule: use --in or --at for one message, --every to repeat")
	}
	if prompt == "" {
		return Result{}, errors.New("schedule: prompt is empty")
	}
	var to registry.Chat
	switch {
	case chat != "":
		var err error
		if to, err = address.Resolve(ctx, reg, chat); err != nil {
			return Result{}, err
		}
	case caller != nil:
		to = *caller
	default:
		return Result{}, errors.New("schedule: chat is required (a shell is not a chat)")
	}
	now := time.Now()
	s := registry.Schedule{ToChat: to.ChatID, Body: prompt, Wake: wake}
	if caller != nil {
		s.FromChat = caller.ChatID
	}
	if every != "" {
		d, err := schedule.ParseInterval(every)
		if err != nil {
			return Result{}, fmt.Errorf("schedule: every: %w", err)
		}
		s.EveryMS, s.NextAt = d.Milliseconds(), now.Add(d).UnixMilli()
	}
	switch {
	case in != "":
		d, err := schedule.ParseInterval(in)
		if err != nil {
			return Result{}, fmt.Errorf("schedule: in: %w", err)
		}
		s.NextAt = now.Add(d).UnixMilli()
	case at != "":
		t, err := schedule.ParseAt(at, now)
		if err != nil {
			return Result{}, fmt.Errorf("schedule: at: %w", err)
		}
		s.NextAt = t.UnixMilli()
	}
	id, err := reg.AddSchedule(ctx, s)
	if err != nil {
		return Result{}, err
	}
	if err := ensureScheduleRunner(ctx, reg); err != nil {
		return Result{}, fmt.Errorf("schedule %d is set but its runner did not start: %w", id, err)
	}
	addr, err := address.Of(ctx, reg, to)
	if err != nil {
		return Result{}, err
	}
	row := scheduleRow{ID: id, To: addr, ToChat: to.ChatID, Next: when(s.NextAt), Body: prompt, Wake: wake}
	text := fmt.Sprintf("schedule %d: %q gets the message at %s", id, addr, row.Next)
	if s.EveryMS > 0 {
		row.Every = schedule.Format(time.Duration(s.EveryMS) * time.Millisecond)
		text += ", then every " + row.Every
	}
	return Result{Text: text, Data: row}, nil
}

func scheduleList(ctx context.Context, reg *registry.Registry, fired bool) (Result, error) {
	all, err := reg.Schedules(ctx, fired)
	if err != nil {
		return Result{}, err
	}
	rows := []scheduleRow{}
	var lines []string
	for _, s := range all {
		if err := ctx.Err(); err != nil { // else every row left reads as one that cannot be told
			return Result{}, err
		}
		addr, unknown := s.ToChat, ""
		to, err := reg.Get(ctx, s.ToChat)
		if err == nil {
			var formed string
			if formed, err = address.Of(ctx, reg, to); err == nil {
				addr = formed
			}
		}
		if err != nil {
			unknown = err.Error()
			jsonlog.Error("schedule", "cannot form the address of a schedule's chat", "schedule", s.ID, "chat", s.ToChat, "error", unknown)
		}
		row := scheduleRow{ID: s.ID, To: addr, ToError: unknown, ToChat: s.ToChat, Next: "-", Body: s.Body, Wake: s.Wake}
		if s.NextAt > 0 {
			row.Next = when(s.NextAt)
		}
		if s.EveryMS > 0 {
			row.Every = schedule.Format(time.Duration(s.EveryMS) * time.Millisecond)
		}
		m, fired, err := reg.LastFired(ctx, s.ID)
		if err != nil {
			row.LastError = "cannot tell: " + err.Error()
			jsonlog.Error("schedule", "cannot tell when a schedule last fired", "schedule", s.ID, "chat", s.ToChat, "error", err.Error())
		} else if fired {
			row.LastAt = when(m.CreatedAt)
			if m.DeliveredAt == 0 {
				row.LastError = m.FailedReason
			}
		}
		rows = append(rows, row)
		line := fmt.Sprintf("%d\t%s\t%s\t%s\t%s", row.ID, row.To, row.Next, dash(row.Every), strings.Join(strings.Fields(row.Body), " "))
		if row.ToError != "" {
			line += "\taddress unknown: " + row.ToError
		}
		if row.LastAt == "" && row.LastError != "" {
			line += "\tlast fired: " + row.LastError
		} else if row.LastError != "" {
			line += "\tlast fired " + row.LastAt + ", not delivered: " + row.LastError
		}
		lines = append(lines, line)
	}
	if len(rows) == 0 {
		return Result{Text: "no schedules", Data: rows}, nil
	}
	return Result{Text: strings.Join(lines, "\n"), Data: rows}, nil
}
