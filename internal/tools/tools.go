// Package tools is the one implementation of crosschat's tools; MCP, the
// command line and a plugin's native tools all call Run.
//
//   - Specs: every tool's name, description and argument schema, the one list
//     each surface registers from.
//   - Run, Result, NeedsCaller: this file. Tools in Specs serve every
//     surface; switch, branch, reload, join, space and end are command-line verbs
//     run through Run too.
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
//   - homes.go: the homes and engine programs the settings file names; Listed, Specs with those names.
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

const chatArg = `"chat":{"type":"string","description":"The chat's address as ls shows it: its name, name#hex, a chat id prefix of 8 or more characters, or an engine session id; self is this chat."}`

// Specs lists every tool; descriptions are written for a model that knows
// nothing else about crosschat.
var Specs = []Spec{
	{"ls", "List the coding-agent chats on this machine (Claude Code, Codex, OpenCode and omp sessions) that crosschat can message. Each row gives the chat's address (pass it to call, status or last), engine, state (idle, busy, waiting, ended), folder and last activity. Running chats only unless all is true, which adds the newest 100 ended ones; chats a kill closed show only with killed. left_out counts the older ones not listed; uncapped lists them all.",
		json.RawMessage(`{"type":"object","properties":{"all":{"type":"boolean","description":"Also list ended chats (newest 100 unless uncapped)."},"killed":{"type":"boolean","description":"List the chats kill closed or hid (newest 100 unless uncapped): alone only them, with all beside the others."},"uncapped":{"type":"boolean","description":"List every ended and killed chat asked for, not only the newest 100."},"engine":{"type":"string","enum":["claude","codex","opencode","omp"],"description":"Only chats of this engine."},"directory":{"type":"string","description":"Only chats working in this folder (absolute path)."}},"additionalProperties":false}`)},
	{"status", "Show one chat in full: its address, chat and session ids, engine, state, model, effort, folder, transcript path, prompt count, last prompt (first 500 characters), last answer time, how full its context window is where the engine records it, when it was born and, if it ended, when and why. With summary, a short model-written summary of its latest exchange is added; with ask, a short model-written account of what it is doing right now, read from its live terminal screen (fails for a chat without a terminal crosschat drives).",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `,"summary":{"type":"boolean","description":"Add a model-written summary of the chat's latest exchange."},"ask":{"type":"boolean","description":"Add a model-written account of what the chat is doing now, from its terminal screen."},"engine":{"type":"string","enum":["claude","codex"],"description":"The engine that writes the summary or account; default claude."},"model":{"type":"string","description":"Its model; default haiku for claude, the engine's own for codex."}},"required":["chat"],"additionalProperties":false}`)},
	{"last", "Show the last answer another chat gave: its full text and when. Says plainly when the chat has answered nothing yet.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `},"required":["chat"],"additionalProperties":false}`)},
	{"call", "Send a message to another chat on this machine, or to several. It reaches that session as a new user turn (or queued into its running turn) with a line naming you and your address, so it can answer with call. Returns the message id and whether it was delivered or queued (and why: a chat that is not running gets it when it resumes). Set wait to block up to that many seconds for the receiver's answer and get its text back; leave wait at 0 to send and move on. Give then to queue further messages that arrive one after the other, each only once the receiver finished the turn before. Set force_now to interrupt the receiver's running turn instead of queueing behind it.",
		json.RawMessage(`{"type":"object","properties":{"to":{"type":"string","description":"The receiver's address as ls shows it; give this or targets."},"targets":{"type":"array","items":{"type":"string"},"minItems":1,"description":"Several receivers' addresses: each gets the message, one result line each."},"message":{"type":"string","description":"The text to send, at most 256 KiB."},"force_now":{"type":"boolean","description":"Interrupt the receiver's running turn and deliver this message at once."},"then":{"type":"array","items":{"type":"string"},"description":"Further messages, each delivered after the receiver answered the one before."},"wait":{"type":"integer","minimum":0,"maximum":600,"description":"Seconds to wait for the receiver's answer (to the last message); 0 (the default) returns once the message is delivered or queued."},"wake":{"type":"boolean","description":"Run one headless turn of a receiver that is not running, so it gets the message now instead of when it is resumed."}},"required":["message"],"additionalProperties":false}`)},
	{"whoami", "Show this chat's own row in crosschat and the address other chats use to reach it.",
		json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
	{"name", "Give a chat a name other chats can address it by; by default this chat. Returns the new address (a name another running chat shares gets a #hex suffix).",
		json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The new name; no '#', ':' or line breaks, not self or me."},"chat":{"type":"string","description":"The chat to name, by its address as ls shows it; default this chat."}},"required":["name"],"additionalProperties":false}`)},
	{"resolve", "Resolve a chat address to its ids and state: one tab-separated line of chat id, engine, session id, state (idle, busy, waiting, ended), hosting (pane: a process in a terminal; headless: one process per turn) and terminal ('-' when none is known).",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `},"required":["chat"],"additionalProperties":false}`)},
	{"capture", "Show what a chat's terminal screen shows now, as text. Fails when the chat has no terminal crosschat drives (a headless chat, or one started outside a terminal crosschat knows).",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `,"tail":{"type":"integer","minimum":0,"description":"Only the last this many lines of the screen and its scrollback; 0 (the default) everything the terminal still holds, scrollback included."}},"required":["chat"],"additionalProperties":false}`)},
	{"keys", "Type keys into a chat's terminal, as a person at its keyboard would: key names such as Enter, Escape, C-c, Up, or literal text when literal is true. Fails when the chat has no terminal crosschat drives. To send a chat a message use call instead.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `,"keys":{"type":"array","items":{"type":"string"},"minItems":1,"description":"The keys in order."},"literal":{"type":"boolean","description":"Type each entry as literal text, not a key name."},"delay":{"type":"integer","minimum":0,"description":"Milliseconds to pause between keys."},"capture":{"type":"boolean","description":"Return the screen after the keys."}},"required":["chat","keys"],"additionalProperties":false}`)},
	{"new", "Start a new coding-agent chat (Claude Code by default) in a folder, in a new terminal window when one can be opened, else headless (each message runs as one turn of a fresh process). A prompt becomes its first message. Returns the new chat's address and chat id; talk to it with call.",
		json.RawMessage(`{"type":"object","properties":{"engine":{"type":"string","enum":["claude","codex","opencode","omp"],"description":"The engine; default claude."},"name":{"type":"string","description":"A name to address it by."},"directory":{"type":"string","description":"The folder it works in (absolute path); default this process's folder."},"model":{"type":"string","description":"The model, as the engine names it."},"effort":{"type":"string","description":"The reasoning effort, as the engine names it."},"home":{"type":"string","description":"` + homeText + `"},"terminal":{"type":"string","enum":["auto","tmux","herdr","none"],"description":"Where it runs: auto (the default) the terminal this chat runs in, else any available one; tmux; herdr; or none for headless."},"space":{"type":"string","description":"The terminal space (tmux session, Herdr workspace) to place its window in."},"prompt":{"type":"string","description":"The first message."},"wait":{"type":"integer","minimum":1,"maximum":600,"description":"Seconds to wait for the answer to prompt, returned in place of the address; leave it out to start the chat and move on."},"env":{"type":"object","additionalProperties":{"type":"string"},"description":"Extra environment variables for the engine process; on Claude Code {\"ENABLE_PROMPT_CACHING_1H\":\"1\"} keeps its prompt cache for an hour, {\"FORCE_PROMPT_CACHING_5M\":\"1\"} for five minutes."},"bin":{"type":"string","description":"The engine binary; leave it out for this machine's own."},"args":{"type":"array","items":{"type":"string"},"description":"Extra arguments for the engine binary; [\"--agent\",\"NAME\"] starts Claude Code or OpenCode as that registered agent."}},"additionalProperties":false}`)},
	{"open", "Show a chat in a terminal window: a running chat's own window, or a headless or ended chat resumed in a new window. Returns the chat's address and, when this caller's own terminal must switch to it, the command that does so.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `,"terminal":{"type":"string","enum":["auto","tmux","herdr"],"description":"Where a resumed chat gets its window; default auto. A named terminal that cannot run is an error. A running chat's window stays where it is."}},"required":["chat"],"additionalProperties":false}`)},
	{"kill", "Stop another chat once its current turn ends (at once when now is true); a pending kill can be cancelled with unkill. A headless chat with no turn running stops at once. A killed chat no longer shows in ls; one that had already ended is only hidden.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `,"now":{"type":"boolean","description":"Stop it now instead of when its turn ends."}},"required":["chat"],"additionalProperties":false}`)},
	{"exit", "Stop this chat itself once the current turn ends. Use when the work is done and nothing more will be asked of this chat.",
		json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
	{"unkill", "Cancel a pending kill of a chat (from kill or exit) before it takes effect, or list a killed chat in ls again; says so when there was neither.",
		json.RawMessage(`{"type":"object","properties":{` + chatArg + `},"required":["chat"],"additionalProperties":false}`)},
	{"save", "Append a chat's conversation, as plain text under a header (its address, engine, session id, folder and the time), to a file; the file is created when missing and never overwritten. By default this chat's own conversation. Returns how many entries were saved.",
		json.RawMessage(`{"type":"object","properties":{"file":{"type":"string","description":"The file to append to; its folder must exist."},"chat":{"type":"string","description":"The chat to save, by its address as ls shows it; default this chat."},"transcript":{"type":"string","description":"A transcript file (.jsonl) to save in place of a chat."}},"required":["file"],"additionalProperties":false}`)},
}

// tools maps each name to its implementation.
var tools = map[string]func(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error){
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
	case "whoami", "call", "ask", "exit":
		return true
	case "name", "save", "branch", "reload", "space":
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
