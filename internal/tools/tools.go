// Package tools is the one implementation of crosschat's tools; MCP, the
// command line and a plugin's native tools all call Run.
//
//   - model.go: the four tools a model gets (Listed) and the worker that brings an answer back.
//   - Run, Result, NeedsCaller: this file. Every other name is a command-line verb run through Run too.
//   - call.go: call, its delivery and answer polls, FireDue.
//   - ask.go: ask, the answer of the turn that took one message.
//   - turn.go: awaitTurn, the wait ask and new share; WithProgress, what the chat does meanwhile.
//   - schedule.go: schedule, the rows that send a message later.
//   - schedule_runner.go: WorkSchedule, the one runner firing schedules on
//     time, and the step that starts it.
//   - view.go: ls, status, last, whoami, name and their text.
//   - save.go: save, a chat's transcript appended to a file.
//   - lifecycle.go: new, open, switch, branch, reload and their shared steps
//     (launch, spawn, post, wait).
//   - homes.go: the homes and engine programs the settings file names.
//   - join.go: join and WorkJoin, crosschat loaded into a chat open before it was installed, and the first prompt typed for a Codex chat with no adapter.
//   - stop.go: kill, exit, unkill, end and stopChat, the one stop door.
//   - screen.go: capture, keys, space, resolve.
//   - work.go: WorkTurn, WorkFinish, WorkReload, the detached workers' bodies.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rezzminator/crosschat/internal/registry"
)

// Result is a tool's answer: Text for a person or model, Data the same
// fields for --json and MCP structured content.
type Result struct {
	Text string
	Data any
}

// tools maps each name to its implementation.
var tools = map[string]func(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error){
	"chats": chats, "message": message, "new_chat": newForUser, "end_chat": endChat,
	"ls": ls, "status": status, "last": last, "call": call, "ask": ask, "schedule": scheduleTool, "whoami": whoami, "name": name, "save": save,
	"resolve": resolve, "capture": capture, "keys": keys, "space": space,
	"new": newChat, "open": openChat, "switch": switchChat, "branch": branch, "reload": reload,
	"join": join,
	"kill": kill, "exit": exitChat, "unkill": unkill, "end": end,
}

// NeedsCaller reports whether tool name with args cannot run without
// knowing the calling chat.
func NeedsCaller(name string, args json.RawMessage) bool {
	switch name {
	case "whoami", "call", "ask", "exit", "message":
		return true
	case "name", "save", "branch", "reload", "space", "end_chat":
		var a struct {
			Chat       string `json:"chat"`
			Transcript string `json:"transcript"`
		}
		_ = json.Unmarshal(args, &a)
		return a.Chat == "" && (name != "save" || a.Transcript == "")
	}
	return false
}

// Run runs tool name for caller (nil: not a chat, such as a shell) with its
// arguments as a JSON object.
func Run(ctx context.Context, reg *registry.Registry, caller *registry.Chat, name string, args json.RawMessage) (Result, error) {
	tool := tools[name]
	if tool == nil {
		return Result{}, fmt.Errorf("unknown tool %q", name)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	if healRestarts(ctx, reg) && caller != nil {
		now, err := reg.Get(ctx, caller.ChatID)
		if err != nil {
			return Result{}, err
		}
		caller = &now
	}
	return tool(ctx, reg, caller, args)
}

// decode reads args strictly into v: an unknown field is an error.
func decode(tool string, args json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s: arguments: %w", tool, err)
	}
	return nil
}

// ErrNotRunning is a verb that needs the chat running, given one that ended.
var ErrNotRunning = errors.New("the chat is not running")
