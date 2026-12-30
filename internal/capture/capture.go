// Package capture turns engine lifecycle input into registry events: hook
// stdin for engines with a hook command, plugin lines for OpenCode and omp. At a
// prompt and a turn's end it drains the chat's pending mail into the hook's
// output, the safety net behind the waker.
//
//   - Hook: `crosschat hook {engine}`; HookOutput, the output forms.
//   - Line, RegisterLine: one plugin line of `crosschat watch`.
//   - claude.go: Claude Code hook stdin.
//   - opencode.go: the OpenCode plugin's lines.
//   - omp.go: the omp extension's lines.
//   - codex.go: Codex hook stdin, the sub-agent filter.
package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/rezzminator/crosschat/internal/autoupdate"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/envelope"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// HookInput is one mapped hook call: the event to record, the engine's name
// for the hook (it labels added context), whether to record at all (false for
// a sub-agent's event and for an end that only precedes a clear), and whether
// the engine may drop the hook's answer, which then carries no mail.
type HookInput struct {
	Event     registry.Event
	HookEvent string
	Record    bool
	Unheard   bool
}

// hookMapper maps one hook's stdin, with the hook process's ancestors, to a
// HookInput.
type hookMapper func(input []byte, ancestors []proc.Process) (HookInput, error)

// LineMapper maps one plugin line of `crosschat watch` to an event; record is
// false for a line that records nothing.
type LineMapper func(line []byte, host proc.Process) (e registry.Event, record bool, err error)

var (
	hookMappers = map[string]hookMapper{}
	lineMappers = map[string]LineMapper{}
)

// RegisterLine sets the line mapper of engine; an engine's capture file calls
// it from init.
func RegisterLine(engine string, m LineMapper) { lineMappers[engine] = m }

// MaxHookInput bounds the hook stdin read (two 256 KiB texts and their JSON).
const MaxHookInput = 4 << 20

// Hook records one hook call of engine and writes the engine's hook output:
// the drained mail, or nothing. Its error is for the log only: the caller
// never fails its engine.
func Hook(ctx context.Context, reg *registry.Registry, engine string, stdin io.Reader, stdout io.Writer, ancestors []proc.Process) error {
	mapper := hookMappers[engine]
	if mapper == nil {
		return fmt.Errorf("hook: engine %q has no hook command", engine)
	}
	input, err := io.ReadAll(io.LimitReader(stdin, MaxHookInput))
	if err != nil {
		return fmt.Errorf("hook %s: read stdin: %w", engine, err)
	}
	in, err := mapper(input, ancestors)
	if err != nil {
		return fmt.Errorf("hook %s: %w", engine, err)
	}
	if engine == "claude" && in.Event.Kind == registry.Start {
		autoupdate.AutoUpdate(os.Getenv)
	}
	if !in.Record {
		return nil
	}
	fromProcess(ctx, &in.Event, os.Getenv)
	chat, err := reg.Record(ctx, in.Event)
	if err != nil {
		return fmt.Errorf("hook %s: %w", engine, err)
	}
	// Mail waiting at a session start is left to the waker, whose injection
	// starts a turn: as this hook's output it would read as delivered, and
	// nothing would answer it until a person typed.
	// So is mail the engine might never read in this hook's output.
	if k := in.Event.Kind; in.Unheard || k != registry.Prompt && k != registry.Stop {
		return nil
	}
	return drain(ctx, reg, chat, in, stdout)
}

// fromProcess adds what the hook's own environment, inherited from the engine
// process, knows: the pane it runs in (rule 11) and, on a Start or Prompt,
// the chat crosschat minted for that process (rule 8).
//
// An event with no host ran under a server several chats share, whose
// environment is another chat's.
func fromProcess(ctx context.Context, e *registry.Event, getenv func(string) string) {
	if e.HostPID == 0 {
		return
	}
	here, err := terminal.Here(ctx, getenv)
	if err != nil {
		// the chat keeps the terminal it was last seen in
		jsonlog.Error("capture", "terminal unknown", "engine", e.Engine, "session", e.SessionID, "error", err.Error())
	}
	e.Terminal = string(here)
	if e.Kind == registry.Start || e.Kind == registry.Prompt {
		e.ChatID = getenv("CROSSCHAT_CHAT")
	}
}

// handLimit bounds the write of a hook's output, made under the database's
// write lock: other writers wait 5 s for it.
var handLimit = 2 * time.Second

// drain claims the chat's pending mail for the hook and writes it in the
// event's output form. It is marked before the output, since a mark that fails
// after it would bring the mail twice, and the marks stand only after the
// output: a hook killed as it writes was never read, so its mail waits again.
// One killed between its output and the commit brings the mail twice, never
// loses it.
func drain(ctx context.Context, reg *registry.Registry, chat registry.Chat, in HookInput, stdout io.Writer) error {
	msgs, err := reg.Claim(ctx, chat.ChatID, registry.ByHook)
	if err != nil || len(msgs) == 0 {
		return err
	}
	var out []byte
	text, err := envelope.Messages(ctx, reg, msgs, engine.CallCommand(chat.Engine, nil))
	if err == nil {
		out, err = HookOutput(in.Event.Kind, in.HookEvent, text)
	}
	handed := false
	if err == nil {
		// A hook told to stop as it writes still commits what it handed out.
		err = reg.HandOver(context.WithoutCancel(ctx), msgs, func() error {
			err := writeWithin(handLimit, stdout, append(out, '\n'))
			handed = err == nil
			return err
		})
	}
	if err == nil {
		return nil
	}
	reason := "hook drain: " + err.Error()
	for _, m := range msgs {
		// Mail that went out and whose marks did not stand keeps its claim, which expires.
		if !handed {
			err = errors.Join(err, reg.Release(context.WithoutCancel(ctx), m.ID, m.ClaimedAt, reason))
		}
	}
	return fmt.Errorf("hook drain of chat %s: %w", chat.ChatID, err)
}

// writeWithin writes p to w, giving up after limit: the hook then ends, and
// its cut output is no JSON the engine reads.
func writeWithin(limit time.Duration, w io.Writer, p []byte) error {
	wrote := make(chan error, 1)
	go func() {
		_, err := w.Write(p)
		wrote <- err
	}()
	select {
	case err := <-wrote:
		if err != nil {
			return fmt.Errorf("write the hook output: %w", err)
		}
		return nil
	case <-time.After(limit):
		return fmt.Errorf("write the hook output: not read within %s", limit)
	}
}

// HookOutput is the hook output carrying text: added context at a
// prompt; at a turn's end a decision not to stop, the text its reason, so
// the session goes on to handle it.
func HookOutput(kind registry.Kind, hookEvent, text string) ([]byte, error) {
	if kind == registry.Stop {
		return json.Marshal(map[string]any{"decision": "block", "reason": text})
	}
	return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": hookEvent, "additionalContext": text}})
}

// Line records one plugin line of engine hosted by host.
func Line(ctx context.Context, reg *registry.Registry, engine string, host proc.Process, line []byte) error {
	mapper := lineMappers[engine]
	if mapper == nil {
		return fmt.Errorf("watch: engine %q has no line mapper", engine)
	}
	e, record, err := mapper(line, host)
	if err != nil {
		return fmt.Errorf("watch %s: %w", engine, err)
	}
	if !record {
		return nil
	}
	if _, err := reg.Record(ctx, e); err != nil {
		return fmt.Errorf("watch %s: %w", engine, err)
	}
	return nil
}
