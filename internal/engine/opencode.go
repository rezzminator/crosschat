package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// OpenCode is OpenCode: one process hosts many sessions, and its plugin
// (opencode.js) is the whole route in: lines to `crosschat watch` record the
// chats and carry the waker's injects and ops (interrupt, rename, select,
// stop: each an op row the watch process sends the plugin as a do line, so
// the in-process capabilities below are registry.Ask).
type OpenCode struct{}

func (OpenCode) Name() string { return "opencode" }

// Home is $OPENCODE_CONFIG_DIR, else ${XDG_CONFIG_HOME:-$HOME/.config}/opencode.
func (OpenCode) Home() string {
	if dir := os.Getenv("OPENCODE_CONFIG_DIR"); dir != "" {
		return dir
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode")
	}
	return filepath.Join(os.Getenv("HOME"), ".config", "opencode")
}

// Host is the first ancestor: the OpenCode process that spawned this one (the
// plugin's tool entry), its start time read through proc when the chain does
// not carry it. `crosschat watch` never calls it: the plugin passes the pid.
func (OpenCode) Host(ancestors []proc.Process, _ string) (proc.Process, error) {
	if len(ancestors) == 0 {
		return proc.Process{}, errors.New("opencode host: this process has no parent")
	}
	host := ancestors[0]
	if host.Start == "" {
		start, err := proc.Start(host.PID)
		if err != nil {
			return proc.Process{}, fmt.Errorf("opencode host: start time of process %d: %w", host.PID, err)
		}
		host.Start = start
	}
	return host, nil
}

// Refresh changes nothing: the plugin's lines are the refresh.
func (OpenCode) Refresh(context.Context, registry.Chat) (registry.Event, error) {
	return registry.Event{}, nil
}

// Wake always fails: the plugin is the only route into an OpenCode session,
// and the waker reaches it as an inject line of `crosschat watch`.
func (OpenCode) Wake(context.Context, registry.Chat, string) error {
	return errors.New("opencode wake: only the opencode plugin can inject into a session (an inject line of `crosschat watch`)")
}

// Caller is the chat of the session id the tool entry passed with --caller
// (meta "session_id"); a process hosts many sessions, so the host says nothing.
func (OpenCode) Caller(ctx context.Context, reg *registry.Registry, _ proc.Process, meta map[string]any, _ map[string]any) (*registry.Chat, error) {
	session, _ := meta["session_id"].(string)
	if session == "" {
		return nil, errors.New("opencode caller: no session id (the plugin passes --caller)")
	}
	c, found, err := reg.BySession(ctx, "opencode", session)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("opencode caller: no chat recorded for session %s", session)
	}
	return &c, nil
}

// openCodeModel is a "provider/model" name as the plugin sends it in an
// inject line; a name that is not one is no tuning.
func openCodeModel(model string) bool { return strings.Contains(model, "/") }

// openCodeOp asks the plugin of c's screen process to run op kind. A chat
// with no session yet, no screen process or no running host has no route,
// said at once rather than after the op's unanswered wait.
func openCodeOp(ctx context.Context, c registry.Chat, kind, arg string) error {
	if c.Pending() || !c.Running() || c.Hosting != registry.HostingPane {
		return &ErrNoRoute{Engine: "opencode", What: kind, Why: "only a running session on a screen has a route"}
	}
	return ask(ctx, c.ChatID, kind, arg)
}

// Interrupt is op interrupt: the plugin aborts the session and acks once it
// is idle (abort drops what OpenCode had queued, so mail is injected after).
func (OpenCode) Interrupt(ctx context.Context, c registry.Chat) error {
	return openCodeOp(ctx, c, "interrupt", "")
}

// Rename is op rename: the plugin updates the session's title.
func (OpenCode) Rename(ctx context.Context, c registry.Chat, name string) error {
	return openCodeOp(ctx, c, "rename", name)
}

// Select is op select: the plugin makes the TUI show the session.
func (OpenCode) Select(ctx context.Context, c registry.Chat) error {
	return openCodeOp(ctx, c, "select", "")
}

// Retune changes nothing in the process: the chat's model and effort go with
// every prompt crosschat injects (inject lines carry them); a prompt the
// person types keeps the screen's own choice.
func (OpenCode) Retune(_ context.Context, c registry.Chat, model, _ string) error {
	if model != "" && !openCodeModel(model) {
		return &ErrNoRoute{Engine: "opencode", What: "retune", Why: fmt.Sprintf("model %q is not provider/model", model)}
	}
	return nil
}

// SharedHost reports whether another running chat lives in c's process.
func (OpenCode) SharedHost(ctx context.Context, reg *registry.Registry, c registry.Chat) (bool, error) {
	chats, err := reg.OnHost(ctx, "opencode", c.HostPID, c.HostStart)
	if err != nil {
		return false, err
	}
	for _, other := range chats {
		if other.ChatID != c.ChatID {
			return true, nil
		}
	}
	return false, nil
}

// Stop is op stop (the TUI's own app.exit) when c is the only running chat
// of its process, SIGTERM to that process when the op goes unanswered; a
// process serving other chats is never exited.
func (o OpenCode) Stop(ctx context.Context, c registry.Chat) error {
	reg, err := openRegistry(ctx)
	if err != nil {
		return err
	}
	defer reg.Close()
	shared, err := o.SharedHost(ctx, reg, c)
	if err != nil {
		return err
	}
	if shared {
		return &ErrNoRoute{Engine: "opencode", What: "stop", Why: "its process serves other chats"}
	}
	err = reg.Ask(ctx, c.ChatID, "stop", "")
	if err == nil || c.HostPID == 0 {
		return err
	}
	if !proc.Alive(c.HostPID, c.HostStart) {
		return nil // the exit took the waker with it before it could finish the op
	}
	jsonlog.Error("opencode", "stop op unanswered: SIGTERM", "chat", c.ChatID, "host_pid", c.HostPID, "error", err.Error())
	return proc.Signal(c.HostPID, c.HostStart, syscall.SIGTERM)
}

// openCodeSession is the flags naming c's session: none while pending (a new
// session), else that session continued.
func openCodeSession(c registry.Chat) []string {
	if c.Pending() {
		return nil
	}
	return []string{"-s", c.SessionID}
}

// openCodeRun is the headless argv: `run --format json` {own} [-m M]
// [--variant E] [--title NAME] [--dir D] {args} -- TEXT.
func openCodeRun(c registry.Chat, s launch.Spec, own []string, title, text string) terminal.Command {
	argv := []string{s.BinOr("opencode"), "run", "--format", "json"}
	if c.Model != "" {
		argv = append(argv, "-m", c.Model)
	}
	if c.Effort != "" {
		argv = append(argv, "--variant", c.Effort)
	}
	if title != "" {
		argv = append(argv, "--title", title)
	}
	if dir := firstOf(s.Dir, c.Directory); dir != "" {
		argv = append(argv, "--dir", dir)
	}
	argv = append(argv, own...)
	argv = append(argv, s.Args...)
	return terminal.Command{Argv: append(argv, "--", text)}
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// openCodeTUI is the screen argv: {bin} [-m M] {own} [--prompt=P] {args}; the
// prompt is one flag=value argument, so a text starting with "-" stays a prompt.
func openCodeTUI(c registry.Chat, s launch.Spec, own []string, prompt string) terminal.Command {
	argv := []string{s.BinOr("opencode")}
	if c.Model != "" {
		argv = append(argv, "-m", c.Model)
	}
	argv = append(argv, own...)
	if prompt != "" {
		argv = append(argv, "--prompt="+prompt)
	}
	return terminal.Command{Argv: append(argv, s.Args...)}
}

// Interactive is `opencode [-m M] [--prompt=P]` for a pending chat, else
// `opencode -s {session}`, in the chat's folder.
func (OpenCode) Interactive(c registry.Chat, s launch.Spec, prompt string) (terminal.Command, error) {
	return openCodeTUI(c, s, openCodeSession(c), prompt), nil
}

// Turn is `opencode run --format json ... [-s {session}] -- TEXT`; a new
// session is titled with the chat's name.
func (OpenCode) Turn(c registry.Chat, s launch.Spec, text string) (terminal.Command, error) {
	if text == "" {
		return terminal.Command{}, errors.New("opencode turn: no text")
	}
	title := ""
	if c.Pending() {
		title = c.Name
	}
	return openCodeRun(c, s, openCodeSession(c), title, text), nil
}

// openCodeEvent is one line of `opencode run --format json`.
type openCodeEvent struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	Part      struct {
		MessageID string `json:"messageID"`
		Text      string `json:"text"`
	} `json:"part"`
	Error struct {
		Name string `json:"name"`
		Data struct {
			Message string `json:"message"`
		} `json:"data"`
	} `json:"error"`
}

// TurnResult reads the JSON lines of a turn: the session of its first line,
// the text parts of the last message that has any as the answer, an error
// line as the turn's error.
func (OpenCode) TurnResult(stdout []byte) (sessionID, answer, turnError string, err error) {
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(nil, 16<<20)
	lastMessage, seen := "", false
	for scanner.Scan() {
		var ev openCodeEvent
		if json.Unmarshal(scanner.Bytes(), &ev) != nil || ev.Type == "" {
			continue // a line that is no event (a banner, a warning)
		}
		seen = true
		if sessionID == "" {
			sessionID = ev.SessionID
		}
		switch ev.Type {
		case "text":
			if ev.Part.MessageID != lastMessage {
				lastMessage, answer = ev.Part.MessageID, ""
			}
			answer += ev.Part.Text
		case "error":
			turnError = firstOf(ev.Error.Data.Message, ev.Error.Name, "the turn ended in an error")
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", "", fmt.Errorf("opencode turn result: %w", err)
	}
	if !seen {
		return "", "", "", errors.New("opencode turn result: no JSON event in the output")
	}
	return sessionID, answer, turnError, nil
}

// Fork is `opencode -s {from} --fork`, as `opencode run -s {from} --fork` on
// prompt when headless; OpenCode names the new session, which the plugin's
// first line (or the turn's JSON) binds to c.
func (OpenCode) Fork(from, c registry.Chat, s launch.Spec, headless bool, prompt string) (terminal.Command, error) {
	if from.Pending() {
		return terminal.Command{}, &ErrNoRoute{Engine: "opencode", What: "fork " + from.ChatID, Why: "it has no session yet"}
	}
	own := []string{"-s", from.SessionID, "--fork"}
	if headless {
		if prompt == "" {
			return terminal.Command{}, errors.New("opencode fork: a headless fork needs a prompt")
		}
		return openCodeRun(c, s, own, c.Name, prompt), nil
	}
	return openCodeTUI(c, s, own, prompt), nil
}

// Dialog is OpenCode's permission or provider question.
func (OpenCode) Dialog(screen string) (string, bool) {
	if !saysAny(screen, "△ Permission required", "Connect a provider") {
		return "", false
	}
	return dialogText(screen), true
}
