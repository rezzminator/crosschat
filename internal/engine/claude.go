package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// Claude is Claude Code: one session per process, each running process
// listed in {home}/sessions/{pid}.json, woken through its messaging socket.
type Claude struct{}

// ClaudeSession is one {home}/sessions/{pid}.json file.
type ClaudeSession struct {
	SessionID           string `json:"sessionId"`
	Name                string `json:"name"`
	NameSource          string `json:"nameSource"` // derived | auto | user
	Status              string `json:"status"`     // idle | busy | waiting
	MessagingSocketPath string `json:"messagingSocketPath"`
	WaitingFor          string `json:"waitingFor"`
	Kind                string `json:"kind"` // interactive, else no person's chat
	Cwd                 string `json:"cwd"`
	StartedAt           int64  `json:"startedAt"` // Unix ms
}

// wakeTimeout bounds one socket write.
const wakeTimeout = 5 * time.Second

// wakeLinger is how long a connection stays open after its frame; tests
// shorten it.
var wakeLinger = 2 * time.Second

// lingering counts the connections still open behind a written frame.
var lingering sync.WaitGroup

// Linger returns once every connection a written frame left open is closed,
// after wakeLinger at most. A process that may have sent one calls it before it
// exits: its end would hang up on the receiver.
func Linger() { lingering.Wait() }

func (Claude) Name() string { return "claude" }

// Home is $CLAUDE_CONFIG_DIR, else $HOME/.claude.
func (Claude) Home() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(os.Getenv("HOME"), ".claude")
}

func claudeSessionPath(home string, pid int) string {
	return filepath.Join(home, "sessions", strconv.Itoa(pid)+".json")
}

// ReadClaudeSession reads the sessions file of the Claude Code process pid.
func ReadClaudeSession(home string, pid int) (ClaudeSession, error) {
	raw, err := os.ReadFile(claudeSessionPath(home, pid))
	if err != nil {
		return ClaudeSession{}, err
	}
	var s ClaudeSession
	if err := json.Unmarshal(raw, &s); err != nil {
		return ClaudeSession{}, fmt.Errorf("read %s: %w", claudeSessionPath(home, pid), err)
	}
	return s, nil
}

// ClaudeName maps a sessions file's name to an event's name and source; a
// derived name is not taken.
func ClaudeName(s ClaudeSession) (name, source string) {
	switch s.NameSource {
	case "user":
		return s.Name, "user"
	case "auto":
		return s.Name, "auto"
	}
	return "", ""
}

// Host is the nearest ancestor with a sessions file; with none, the direct
// parent (the process that runs hooks and MCP children).
func (Claude) Host(ancestors []proc.Process, home string) (proc.Process, error) {
	// The walk stops at the first process that is no shell: a headless
	// `claude -p` writes no sessions file, and walking past it would name an
	// outer interactive chat (the one that launched it) as this chat's host.
	for _, p := range ancestors {
		if _, err := os.Stat(claudeSessionPath(home, p.PID)); err == nil || !shellProcess(p) {
			return p, nil
		}
	}
	if len(ancestors) == 0 {
		return proc.Process{}, errors.New("claude host: this process has no parent")
	}
	return ancestors[0], nil
}

// shellProcess is a shell a hook command or launcher runs through, never a host.
func shellProcess(p proc.Process) bool {
	if len(p.Args) == 0 {
		return false
	}
	switch strings.TrimPrefix(filepath.Base(p.Args[0]), "-") {
	case "sh", "bash", "zsh", "dash", "fish", "ksh":
		return true
	}
	return false
}

// Refresh reads the host's sessions file: status, a user or auto name, the
// socket; a different session id there is a /clear the hooks did not report,
// recorded as a Start with source clear. A missing file changes nothing.
func (Claude) Refresh(ctx context.Context, c registry.Chat) (registry.Event, error) {
	home := c.Home
	if home == "" {
		home = Claude{}.Home()
	}
	s, err := ReadClaudeSession(home, c.HostPID)
	if errors.Is(err, fs.ErrNotExist) {
		return registry.Event{}, nil
	}
	if err != nil {
		return registry.Event{}, fmt.Errorf("claude refresh of chat %s: %w", c.ChatID, err)
	}
	name, source := ClaudeName(s)
	e := registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: c.SessionID, HostPID: c.HostPID, HostStart: c.HostStart, Home: home, Wake: s.MessagingSocketPath}
	if name != "" && (name != c.Name || source != c.NameSource) {
		e.Name, e.NameSource = name, source
	}
	e.State = claudeState(s.Status)
	if e.State == registry.StateWaiting {
		e.WaitingFor = s.WaitingFor
	}
	if s.SessionID != "" && s.SessionID != c.SessionID {
		e.Kind, e.SessionID, e.Source, e.State = registry.Start, s.SessionID, "clear", ""
		return e, nil
	}
	if e.Name == "" && (e.State == "" || e.State == c.State) && (e.Wake == "" || e.Wake == c.Wake) && e.WaitingFor == c.WaitingFor {
		return registry.Event{}, nil
	}
	return e, nil
}

// claudeState is the chat state a sessions file's status states, "" for one it
// does not. "shell" is a finished turn with a background shell still running.
func claudeState(status string) string {
	switch status {
	case "shell":
		return registry.StateIdle
	case registry.StateIdle, registry.StateBusy, registry.StateWaiting:
		return status
	}
	return ""
}

// Wake writes one user frame to the chat's messaging socket (fallback: this
// process's CLAUDE_CODE_MESSAGING_SOCKET). The socket never answers: a
// complete write is the delivery, and Wake returns with it (Linger). It must run in the receiver's own MCP
// child; a frame from another process waits behind a dialog.
func (Claude) Wake(ctx context.Context, c registry.Chat, text string) error {
	return claudeSend(ctx, c, "wake", text)
}

// claudeSend is the one writer of a frame to a chat's messaging socket; what
// names the caller in its errors.
func claudeSend(ctx context.Context, c registry.Chat, what, text string) error {
	socket := c.Wake
	if socket == "" {
		socket = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET")
	}
	if socket == "" {
		return fmt.Errorf("claude %s of chat %s: no messaging socket recorded", what, c.ChatID)
	}
	frame, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	if err != nil {
		return fmt.Errorf("claude %s of chat %s: %w", what, c.ChatID, err)
	}
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return fmt.Errorf("claude %s of chat %s: %w", what, c.ChatID, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetWriteDeadline(deadline); err != nil {
			conn.Close()
			return fmt.Errorf("claude %s of chat %s: %w", what, c.ChatID, err)
		}
	}
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		conn.Close()
		return fmt.Errorf("claude %s of chat %s: write %s: %w", what, c.ChatID, socket, err)
	}
	// Claude Code verifies the sender's pid on the open connection; a frame
	// whose sender already hung up arrives "from an unidentified session" and
	// a bypass-mode receiver holds it behind a dialog. Stay connected until
	// Claude Code closes or wakeLinger passes; it never sends a byte. The frame
	// is delivered already, so the caller does not wait for that.
	if err := conn.SetReadDeadline(time.Now().Add(wakeLinger)); err != nil {
		conn.Close()
		jsonlog.Error("claude", "no linger after the frame went out", "chat", c.ChatID, "error", err.Error())
		return nil // written: an error here would send it again
	}
	lingering.Go(func() {
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn) // ends on EOF or the deadline; neither is a delivery failure
	})
	return nil
}

// Caller is the one running claude chat hosted by host (the MCP child's
// parent). A host the registry holds no chat for (crosschat loaded mid-
// session) is adopted from its sessions file through the recording door.
func (Claude) Caller(ctx context.Context, reg *registry.Registry, host proc.Process, meta map[string]any, args map[string]any) (*registry.Chat, error) {
	chats, err := reg.OnHost(ctx, "claude", host.PID, host.Start)
	if err != nil {
		return nil, err
	}
	switch len(chats) {
	case 1:
		return &chats[0], nil
	case 0:
	default:
		ids := make([]string, len(chats))
		for i, c := range chats {
			ids[i] = c.ChatID
		}
		return nil, fmt.Errorf("claude caller: %d running chats on process %d (%s)", len(chats), host.PID, strings.Join(ids, ", "))
	}
	home := Claude{}.Home()
	s, err := ReadClaudeSession(home, host.PID)
	if err != nil {
		return nil, fmt.Errorf("claude caller: no chat recorded for process %d and its sessions file is unreadable: %w", host.PID, err)
	}
	if s.SessionID == "" {
		return nil, fmt.Errorf("claude caller: the sessions file of process %d names no session", host.PID)
	}
	name, source := ClaudeName(s)
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: s.SessionID, Home: home, HostPID: host.PID, HostStart: host.Start, Wake: s.MessagingSocketPath, Name: name, NameSource: source})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// RunningSessions lists the session ids of every live Claude Code process
// with a sessions file under home.
func (Claude) RunningSessions(home string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(home, "sessions"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list claude sessions: %w", err)
	}
	var out []string
	for _, entry := range entries {
		pid, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil || !strings.HasSuffix(entry.Name(), ".json") || !proc.Alive(pid, "") {
			continue
		}
		s, err := ReadClaudeSession(home, pid)
		if err != nil || s.SessionID == "" {
			continue
		}
		out = append(out, s.SessionID)
	}
	return out, nil
}

// HomeVar is the variable naming a Claude Code home.
func (Claude) HomeVar() string { return "CLAUDE_CONFIG_DIR" }

// claudeTuning is the model and effort flags of a chat.
func claudeTuning(c registry.Chat) []string {
	var out []string
	if c.Model != "" {
		out = append(out, "--model", c.Model)
	}
	if c.Effort != "" {
		out = append(out, "--effort", c.Effort)
	}
	return out
}

// claudeSession is the flags naming c's session: a new one (the chat id is a
// UUID, so it is the session id) while pending, else that session resumed.
func claudeSession(c registry.Chat) []string {
	if !c.Pending() {
		return []string{"--resume", c.SessionID}
	}
	out := []string{"--session-id", c.ChatID}
	if c.Name != "" {
		out = append(out, "-n", c.Name)
	}
	return out
}

// claudeArgv is {bin} {crosschat's flags} {tuning} {the caller's args} and
// the text after "--", so a text starting with "-" or following a variadic
// flag (--add-dir) is still the prompt.
func claudeArgv(s launch.Spec, own []string, c registry.Chat, text string) []string {
	argv := append([]string{s.BinOr("claude")}, own...)
	argv = append(argv, claudeTuning(c)...)
	argv = append(argv, s.EngineArgs()...)
	if text != "" {
		argv = append(argv, "--", text)
	}
	return argv
}

// Interactive is `claude --session-id {chat id} [-n NAME]` for a pending chat,
// else `claude --resume {session}`; the prompt opens a pending chat's first turn.
func (Claude) Interactive(c registry.Chat, s launch.Spec, prompt string) (terminal.Command, error) {
	own := claudeSession(c)
	if c.Pending() && claudeNamesSession(s.First) {
		own = own[2:] // without --session-id
	}
	return terminal.Command{Argv: claudeArgv(s, own, c, prompt)}, nil
}

// claudeNamesSession reports whether args pick the session themselves: a resume (its picker included), a
// continue or an id of their own. Claude Code refuses --session-id beside the first two.
func claudeNamesSession(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "--resume", "--continue", "--session-id", "--from-pr":
			return true
		}
		if strings.HasPrefix(a, "-r") || strings.HasPrefix(a, "-c") { // -r ID, -rID, -c
			return true
		}
	}
	return false
}

// Turn is `claude -p --output-format json {session} ... -- TEXT`.
func (Claude) Turn(c registry.Chat, s launch.Spec, text string) (terminal.Command, error) {
	if text == "" {
		return terminal.Command{}, errors.New("claude turn: no text")
	}
	return terminal.Command{Argv: claudeArgv(s, append([]string{"-p", "--output-format", "json"}, claudeSession(c)...), c, text)}, nil
}

// claudeResult is the JSON `claude -p --output-format json` prints.
type claudeResult struct {
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
	Subtype   string `json:"subtype"`
}

// TurnResult reads the result JSON: its session, its answer, and the answer
// as the turn's error when is_error is set.
func (Claude) TurnResult(stdout []byte) (sessionID, answer, turnError string, err error) {
	var r claudeResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &r); err != nil {
		return "", "", "", fmt.Errorf("claude turn result: %w", err)
	}
	if r.IsError {
		why := r.Result
		if why == "" {
			why = r.Subtype
		}
		if why == "" {
			why = "the turn ended in an error"
		}
		return r.SessionID, "", why, nil
	}
	return r.SessionID, r.Result, "", nil
}

// Fork is `claude --resume {from} --fork-session --session-id {chat id}`, as
// a headless turn on prompt when headless.
func (Claude) Fork(from, c registry.Chat, s launch.Spec, headless bool, prompt string) (terminal.Command, error) {
	if from.Pending() {
		return terminal.Command{}, &ErrNoRoute{Engine: "claude", What: "fork " + from.ChatID, Why: "it has no session yet"}
	}
	own := []string{"--resume", from.SessionID, "--fork-session", "--session-id", c.ChatID}
	if c.Name != "" {
		own = append(own, "-n", c.Name)
	}
	if headless {
		if prompt == "" {
			return terminal.Command{}, errors.New("claude fork: a headless fork needs a prompt")
		}
		own = append([]string{"-p", "--output-format", "json"}, own...)
	}
	return terminal.Command{Argv: claudeArgv(s, own, c, prompt)}, nil
}

// claudeModuleMarker is the file the plugin's function-hook module
// (hooks/claude-module.mjs) writes at session start in the state directory:
// claude-module/socket-{the messaging socket's base name}, holding the socket's
// path. One written since the host started says the module runs in the
// process behind that socket. (An environment variable set at session start
// does not reach an MCP child started beside it: run live.)
func claudeModuleMarker(state, socket string) string {
	return filepath.Join(state, "claude-module", "socket-"+filepath.Base(socket))
}

// claudeModuleLoaded reports whether the module's marker for socket was
// written by the process that started at hostStart (seconds, as proc
// records it; "" skips the age check).
func claudeModuleLoaded(state, socket, hostStart string) bool {
	return socket != "" && claudeMarked(claudeModuleMarker(state, socket), socket, hostStart)
}

func claudeMarked(path, socket, hostStart string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != socket {
		return false
	}
	if hostStart == "" {
		return true
	}
	started, err := strconv.ParseFloat(hostStart, 64)
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && float64(info.ModTime().UnixNano())/1e9 >= started
}

// claudeCommands is the marker of a module that takes op command, named and
// aged as claudeModuleMarker's: an older module would let that frame through
// to the model as a message.
func claudeCommands(state, socket, hostStart string) bool {
	return claudeMarked(filepath.Join(state, "claude-module", "command-"+filepath.Base(socket)), socket, hostStart)
}

// claudeOpPrefix opens an op frame; the module consumes a delivery that is
// this prefix and one JSON object on one line, and passes every other on.
const claudeOpPrefix = "crosschat-op "

// claudeAckWait bounds the wait for the module's answer; it stays under
// registry.Ask's 10 s so an op's own error reaches the asker.
var claudeAckWait = 7 * time.Second

// claudeOp is an op frame's JSON: the op and the file the module answers in.
type claudeOp struct {
	Kind string `json:"kind"`
	Arg  string `json:"arg"`
	Ack  string `json:"ack"`
}

// claudeAck is the module's answer: "" done (or queued behind a running
// turn), else why the op failed.
type claudeAck struct {
	Error *string `json:"error"`
}

// Perform runs interrupt, rename, retune, stop and a slash command through the function-hook
// module: an op frame on the chat's own messaging socket that the module's
// session.receive consumes before it becomes a turn, answered in a file
// under the state directory. Without the module (function hooks off) every
// op has no route: SIGINT would end an interactive Claude Code process
// rather than its turn (run live), so an interrupt falls back to Escape
// through the chat's terminal and the rest to their callers' fallbacks.
func (Claude) Perform(ctx context.Context, c registry.Chat, kind, arg string) error {
	switch kind {
	case "interrupt", "rename", "retune", "stop", "command":
	default:
		return &ErrNoRoute{Engine: "claude", What: "perform " + kind, Why: "no in-process route"}
	}
	state, err := paths.StateDir()
	if err != nil {
		return err
	}
	socket := c.Wake
	if socket == "" {
		socket = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET")
	}
	if !claudeModuleLoaded(state, socket, c.HostStart) {
		return &ErrNoRoute{Engine: "claude", What: "perform " + kind, Why: claudeModuleOff}
	}
	if kind == "command" && !claudeCommands(state, socket, c.HostStart) {
		return &ErrNoRoute{Engine: "claude", What: "run " + arg, Why: "this chat's function-hook module is older than commands"}
	}
	dir := filepath.Join(state, "claude-module")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("claude op %s of chat %s: %w", kind, c.ChatID, err)
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("claude op %s of chat %s: %w", kind, c.ChatID, err)
	}
	ack := filepath.Join(dir, hex.EncodeToString(nonce))
	frame, err := json.Marshal(claudeOp{Kind: kind, Arg: arg, Ack: ack})
	if err != nil {
		return fmt.Errorf("claude op %s of chat %s: %w", kind, c.ChatID, err)
	}
	if err := claudeSend(ctx, c, "op "+kind, claudeOpPrefix+string(frame)); err != nil {
		return err
	}
	err = claudeAwaitAck(ctx, c, kind, ack)
	if refused := new(claudeRefusal); kind == "command" && errors.As(err, &refused) {
		return &ErrNoRoute{Engine: "claude", What: "run " + arg, Why: refused.why} // it never ran
	} else if kind == "command" && err != nil {
		return fmt.Errorf("%w: %w", terminal.ErrUnconfirmed, err)
	}
	return err
}

// claudeRefusal is the module's own no to an op.
type claudeRefusal struct{ kind, chatID, why string }

func (e *claudeRefusal) Error() string {
	return fmt.Sprintf("claude op %s of chat %s: %s", e.kind, e.chatID, e.why)
}

// claudeAwaitAck waits up to claudeAckWait for the module's answer at ack,
// read whole (a reader can find it part written), then removes it.
func claudeAwaitAck(ctx context.Context, c registry.Chat, kind, ack string) error {
	deadline := time.Now().Add(claudeAckWait)
	for {
		if raw, err := os.ReadFile(ack); err == nil {
			var a claudeAck
			if json.Unmarshal(raw, &a) == nil && a.Error != nil {
				if err := os.Remove(ack); err != nil {
					return fmt.Errorf("claude op %s of chat %s: %w", kind, c.ChatID, err)
				}
				if *a.Error != "" {
					return &claudeRefusal{kind, c.ChatID, *a.Error}
				}
				return nil
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("claude op %s of chat %s: %w", kind, c.ChatID, err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("claude op %s of chat %s: the function-hook module did not answer in %s", kind, c.ChatID, claudeAckWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// claudeModuleOn reports whether c's running process runs the module, so an
// op asked of it has a route; any failure to tell is no.
func claudeModuleOn(c registry.Chat) bool {
	state, err := paths.StateDir()
	return err == nil && claudeModuleLoaded(state, c.Wake, c.HostStart)
}

// claudeModuleOff is why an op has no route in a chat without the plugin's module.
const claudeModuleOff = "the function-hook module is not loaded in this chat (Claude Code 2.1.287 or later loads it at a chat's start)"

// claudeAsk runs an op in a running pane chat's own process; any failure
// (no module, no waker, the op refused) is no route, so the caller falls
// back.
func claudeAsk(ctx context.Context, c registry.Chat, kind, arg string) error {
	if !c.Running() || c.Hosting != registry.HostingPane || c.HostPID == 0 {
		return &ErrNoRoute{Engine: "claude", What: kind + " chat " + c.ChatID, Why: "it has no running screen"}
	}
	if !claudeModuleOn(c) {
		return &ErrNoRoute{Engine: "claude", What: kind + " chat " + c.ChatID, Why: claudeModuleOff}
	}
	if err := ask(ctx, c.ChatID, kind, arg); err != nil {
		return &ErrNoRoute{Engine: "claude", What: kind + " chat " + c.ChatID, Why: err.Error()}
	}
	return nil
}

// Interrupt aborts a running pane chat's turn through the module.
func (Claude) Interrupt(ctx context.Context, c registry.Chat) error {
	return claudeAsk(ctx, c, "interrupt", "")
}

// Retune runs /model and /effort in a running pane chat through the module;
// without it the caller restarts the chat.
func (Claude) Retune(ctx context.Context, c registry.Chat, model, effort string) error {
	if model == "" && effort == "" {
		return errors.New("claude retune: no model or effort")
	}
	for _, v := range []string{model, effort} {
		if strings.ContainsAny(v, " \t\r\n") {
			return fmt.Errorf("claude retune: %q is no model or effort name", v)
		}
	}
	arg, err := json.Marshal(struct {
		Model  string `json:"model,omitempty"`
		Effort string `json:"effort,omitempty"`
	}{model, effort})
	if err != nil {
		return fmt.Errorf("claude retune: %w", err)
	}
	return claudeAsk(ctx, c, "retune", string(arg))
}

// Stop runs /exit in a running pane chat through the module, else SIGTERM
// to the host, checked by pid and start time; a headless chat has no
// resident process.
func (Claude) Stop(ctx context.Context, c registry.Chat) error {
	if c.Hosting == registry.HostingHeadless || c.HostPID == 0 {
		return nil
	}
	if err := claudeAsk(ctx, c, "stop", ""); err == nil {
		return nil
	}
	return proc.Signal(c.HostPID, c.HostStart, syscall.SIGTERM)
}

// Rename writes the name into the session's own record: a running pane chat
// runs /rename through the module; while no process holds the session (an
// ended chat or an idle headless one), the transcript takes the line /rename
// writes there.
func (Claude) Rename(ctx context.Context, c registry.Chat, name string) error {
	if c.Pending() {
		return &ErrNoRoute{Engine: "claude", What: "rename", Why: "the chat has no session yet; its first session takes the name"}
	}
	if c.Running() && c.Hosting == registry.HostingPane && claudeModuleOn(c) {
		return claudeAsk(ctx, c, "rename", name)
	}
	held := c.Running() && (c.Hosting != registry.HostingHeadless || c.State != registry.StateIdle || (c.RunnerPID != 0 && proc.Alive(c.RunnerPID, c.RunnerStart)))
	if held {
		return &ErrNoRoute{Engine: "claude", What: "rename a running session", Why: "only the running process can, and it has no outside route"}
	}
	if c.Home == "" {
		c.Home = Claude{}.Home()
	}
	err := transcript.TitleClaude(c, name)
	if errors.Is(err, transcript.ErrNotFound) {
		return &ErrNoRoute{Engine: "claude", What: "rename", Why: "the session has no transcript"}
	}
	return err
}

// Dialog is Claude Code's folder-trust question, numbered or not, or a
// numbered permission choice.
func (Claude) Dialog(screen string) (string, bool) {
	trust := saysAny(screen, "Yes, I trust this folder", "Yes, I trust this repository") &&
		saysAny(screen, "No, exit", "No, continue without these permissions")
	if !trust && !choosing(screen, "❯") {
		return "", false
	}
	return dialogText(screen), true
}

// Input is the text between the two rules around Claude Code's input.
func (Claude) Input(screen string) (string, bool) {
	rule := func(line string) bool { return strings.HasPrefix(line, "───") }
	return boxed(screen, "❯", rule, rule)
}
