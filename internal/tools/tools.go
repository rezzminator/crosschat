// Package tools is the one implementation of crosschat's tools; MCP, the
// command line and a plugin's native tools all call Run.
//
//   - Specs: every tool's name, description and argument schema, the one list
//     each surface registers from.
//   - Run, Result, NeedsCaller: this file.
//   - call.go: call, its delivery and answer polls.
//   - view.go: ls, status, last, whoami, name and their text.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/rezzminator/crosschat/internal/registry"
)

// Spec is one tool as every surface registers it.
type Spec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Result is a tool's answer: Text for a person or model, Data the same
// fields for --json and MCP structured content.
type Result struct {
	Text string
	Data any
}

const chatArg = `"chat":{"type":"string","description":"The chat's address as ls shows it: its name, name#hex, a chat id prefix of 8 or more characters, or an engine session id."}`

// Specs lists every tool; descriptions are written for a model that knows
// nothing else about crosschat.
var Specs = []Spec{
	{"ls", "List the coding-agent chats on this machine (Claude Code, Codex and OpenCode sessions) that crosschat can message. Each row gives the chat's address (pass it to call, status or last), engine, state (idle, busy, waiting, ended), folder and last activity. Running chats only unless all is true, which adds the newest 100 ended ones.",
		json.RawMessage(`{"type":"object","properties":{"all":{"type":"boolean","description":"Also list ended chats (newest 100)."},"engine":{"type":"string","enum":["claude","codex","opencode"],"description":"Only chats of this engine."},"directory":{"type":"string","description":"Only chats working in this folder (absolute path)."}},"additionalProperties":false}`)},
	{"status", "Show one chat in full: its address, chat and session ids, engine, state, model, effort, folder, transcript path, prompt count, last prompt (first 500 characters), last answer time, when it was born and, if it ended, when and why.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `},"required":["chat"],"additionalProperties":false}`)},
	{"last", "Show the last answer another chat gave: its full text and when. Says plainly when the chat has answered nothing yet.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `},"required":["chat"],"additionalProperties":false}`)},
	{"call", "Send a message to another chat on this machine. It reaches that session as a new user turn (or queued into its running turn) with a line naming you and your address, so it can answer with call. Returns the message id and whether it was delivered or queued (and why: a chat that is not running gets it when it resumes). Set wait to block up to that many seconds for the receiver's answer to this message and get its text back; leave wait at 0 to send and move on.",
		json.RawMessage(`{"type":"object","properties":{"to":{"type":"string","description":"The receiver's address as ls shows it."},"message":{"type":"string","description":"The text to send, at most 256 KiB."},"wait":{"type":"integer","minimum":0,"maximum":600,"description":"Seconds to wait for the receiver's answer; 0 (the default) returns once the message is delivered or queued."}},"required":["to","message"],"additionalProperties":false}`)},
	{"whoami", "Show this chat's own row in crosschat and the address other chats use to reach it.",
		json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
	{"name", "Give a chat a name other chats can address it by; by default this chat. Returns the new address (a name another running chat shares gets a #hex suffix).",
		json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The new name; no '#', ':' or line breaks."},"chat":{"type":"string","description":"The chat to name, by its address as ls shows it; default this chat."}},"required":["name"],"additionalProperties":false}`)},
}

// tools maps each name to its implementation.
var tools = map[string]func(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error){
	"ls": ls, "status": status, "last": last, "call": call, "whoami": whoami, "name": name,
}

// NeedsCaller reports whether tool name with args cannot run without
// knowing the calling chat.
func NeedsCaller(name string, args json.RawMessage) bool {
	switch name {
	case "whoami", "call":
		return true
	case "name":
		var a struct {
			Chat string `json:"chat"`
		}
		_ = json.Unmarshal(args, &a)
		return a.Chat == ""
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
