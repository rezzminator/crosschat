package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// Codex is the Codex adapter: one thread at a time per process, named in
// {home}/session_index.jsonl, woken through the app server that runs its
// thread (codexserver.go), else by `codex queue`.
type Codex struct{}

const (
	// codexIndexTail is how much of the session index Refresh reads from its end.
	codexIndexTail = 64 << 10
	// codexTitleWait is how long after a chat was named Codex's own title of
	// its first turn may still land (0.5 s seen live).
	codexTitleWait = 30 * time.Second
)

// codexQueueTimeout bounds one `codex queue` run; tests shorten it.
var codexQueueTimeout = 15 * time.Second

// executableOf is the program path of a pid; tests replace it.
var executableOf = proc.Executable

// argsOf and environmentOf are the command line and the environment of a pid; tests replace them.
var (
	argsOf        = proc.Args
	environmentOf = proc.Env
)

func (Codex) Name() string { return "codex" }

// Home is $CODEX_HOME, else $HOME/.codex.
func (Codex) Home() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	return filepath.Join(os.Getenv("HOME"), ".codex")
}

// Host is the nearest ancestor whose executable's base name is codex; with
// none, the direct parent (the process that runs hooks and MCP children). It
// may be the shared app server (see SharedServer).
func (Codex) Host(ancestors []proc.Process, _ string) (proc.Process, error) {
	for _, p := range ancestors {
		if len(p.Args) > 0 && filepath.Base(p.Args[0]) == "codex" {
			return p, nil
		}
		if exe, err := executableOf(p.PID); err == nil && filepath.Base(exe) == "codex" {
			return p, nil
		}
	}
	if len(ancestors) == 0 {
		return proc.Process{}, errors.New("codex host: this process has no parent")
	}
	return ancestors[0], nil
}

// SharedServer reports whether host is Codex's background app server, which
// runs the hooks and MCP children of every chat of its home whose screen was
// started without --no-daemon: it is no one chat's process, and its
// environment is that of the screen that started it first.
//
// The server crosschat starts for one chat's screen is that chat's own process.
func (Codex) SharedServer(host proc.Process) bool {
	return slices.Contains(host.Args, "app-server") && !codexOwnServer(host.Args)
}

// CodexName is the thread_name of the last line of the session index in
// home whose id is session, read from the last 64 KiB; "" when it has none.
func CodexName(home, session string) (string, error) {
	names, err := codexNames(home, session)
	if err != nil || len(names) == 0 {
		return "", err
	}
	return names[0].name, nil
}

// codexNamed is one name the index gives a thread, at zero when its time is unreadable.
type codexNamed struct {
	name string
	at   time.Time
}

// codexNames are the names the index's tail gives the thread, newest first.
func codexNames(home, session string) ([]codexNamed, error) {
	lines, err := transcript.TailLines(filepath.Join(home, "session_index.jsonl"), codexIndexTail)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read codex session index: %w", err)
	}
	var names []codexNamed
	for i := len(lines) - 1; i >= 0; i-- {
		var line struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
			UpdatedAt  string `json:"updated_at"`
		}
		if json.Unmarshal(lines[i], &line) == nil && line.ID == session {
			at, _ := time.Parse(time.RFC3339Nano, line.UpdatedAt)
			names = append(names, codexNamed{line.ThreadName, at})
		}
	}
	return names, nil
}

// Resumed is the thread of `codex … resume THREAD`: Codex fires no hook for
// a resumed thread until its first prompt, so mail queued for it would wait
// for the user without this. `resume --last` and the picker name no thread.
func (Codex) Resumed(host proc.Process) string {
	args := host.Args
	if codexOwnServer(args) {
		env, err := environmentOf(host.PID)
		if err != nil {
			return ""
		}
		args = codexScreenArgs(env)
	}
	for i, a := range args {
		if a != "resume" {
			continue
		}
		for _, b := range args[i+1:] {
			if _, err := uuid.Parse(b); err == nil {
				return b
			}
		}
	}
	return ""
}

// Refresh reads the thread's name from the session index (Codex does not say
// who named it, so the source is engine, but a name written after the one the
// chat goes by is a person's /rename, unless it is the title Codex gives a
// thread in its first turn) and, for a busy chat, whether its
// rollout ends on an interrupted turn: an Escape fires no Stop hook, so the
// rollout's turn_aborted is the only word that the turn is over.
func (Codex) Refresh(ctx context.Context, c registry.Chat) (registry.Event, error) {
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	names, err := codexNames(home, c.SessionID)
	if err != nil {
		return registry.Event{}, fmt.Errorf("codex refresh of chat %s: %w", c.ChatID, err)
	}
	var e registry.Event
	switch {
	case len(names) == 0 || names[0].name == "":
	case codexRenamed(c, names):
		e = registry.Event{Name: names[0].name, NameSource: "user"}
	case names[0].name != c.Name || c.NameSource != "engine":
		e = registry.Event{Name: names[0].name, NameSource: "engine"}
	}
	// An Escape ends a turn, a waiting one too, with no Stop hook; a prompt
	// typed after it is recorded before its task_started reaches the rollout.
	if (c.State == registry.StateBusy || c.State == registry.StateWaiting) && c.TranscriptPath != "" {
		aborted, at, err := codexTurnAborted(c.TranscriptPath)
		if err != nil {
			return registry.Event{}, fmt.Errorf("codex refresh of chat %s: %w", c.ChatID, err)
		}
		if aborted && (at == 0 || at >= c.LastPromptAt) {
			e.State = registry.StateIdle
		}
	}
	if e.Name == "" && e.State == "" {
		return registry.Event{}, nil
	}
	e.Kind, e.Engine, e.SessionID, e.HostPID, e.HostStart, e.Home = registry.Refresh, "codex", c.SessionID, c.HostPID, c.HostStart, home
	return e, nil
}

// codexRenamed reports whether the newest of names is a person's /rename of c.
// shortcut: Codex does not mark its own title, so a /rename typed within
// codexTitleWait of the thread's first name is read as that title; once the
// index says who named a thread, ask it.
func codexRenamed(c registry.Chat, names []codexNamed) bool {
	if c.Name == "" || names[0].name == c.Name {
		return false
	}
	own := slices.IndexFunc(names, func(n codexNamed) bool { return n.name == c.Name })
	if own < 0 {
		return false
	}
	titled := own == len(names)-1 && !names[0].at.IsZero() && names[0].at.Sub(names[own].at) <= codexTitleWait
	return !titled
}

// codexTurnAborted reports whether the rollout's last turn event, within its
// tail, is turn_aborted rather than a task_started or task_complete, and when
// it was written in Unix ms (0 when the line carries no timestamp).
func codexTurnAborted(path string) (bool, int64, error) {
	lines, err := transcript.TailLines(path, codexIndexTail)
	if errors.Is(err, fs.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read codex rollout: %w", err)
	}
	for i := len(lines) - 1; i >= 0; i-- {
		var line struct {
			Timestamp time.Time `json:"timestamp"`
			Payload   struct {
				Type string `json:"type"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[i], &line) != nil {
			continue
		}
		switch line.Payload.Type {
		case "turn_aborted":
			if line.Timestamp.IsZero() {
				return true, 0, nil
			}
			return true, line.Timestamp.UnixMilli(), nil
		case "task_started", "task_complete":
			return false, 0, nil
		}
	}
	return false, 0, nil
}

// Wake gives the thread text through the app server that runs it, whatever
// state the chat is in. A screen with no such server (started by hand under
// --no-daemon, or by an older crosschat) gets it by the host's own `codex
// queue`, run with the chat's home: exit 0 is the delivery, Codex starts the turn itself 5 to
// 10 s later. Two cases of that screen are typed, for `codex queue` serves
// neither (run live): a thread before its first prompt, and one whose last turn
// was interrupted. It must run in the receiver's MCP child, outside the session's sandbox.
func (Codex) Wake(ctx context.Context, c registry.Chat, text string) error {
	err := codexSend(ctx, c, text)
	if noRoute := new(ErrNoRoute); !errors.As(err, &noRoute) {
		return err
	}
	jsonlog.Info("codex", "message not sent through an app server", "chat", c.ChatID, "error", err.Error())
	unstarted, err := Codex{}.Unstarted(c)
	if err != nil {
		return fmt.Errorf("codex wake of chat %s: %w", c.ChatID, err)
	}
	if unstarted {
		return Codex{}.FirstPrompt(ctx, c, text)
	}
	// An interrupted turn leaves every queued message waiting for a turn that
	// ends normally (run live), so the text is typed into the pane instead.
	if c.Terminal != "" {
		if aborted, _, err := codexTurnAborted(c.TranscriptPath); err == nil && aborted {
			return codexType(ctx, c, text)
		}
	}
	// A chat of the shared app server names no host: the `codex` on PATH queues for it.
	exe := "codex"
	if c.HostPID != 0 {
		if exe, err = executableOf(c.HostPID); err != nil {
			return fmt.Errorf("codex wake of chat %s: %w", c.ChatID, err)
		}
	}
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	ctx, cancel := context.WithTimeout(ctx, codexQueueTimeout)
	defer cancel()
	var stderr bytes.Buffer
	// --flag=value: a body starting with '-' must never parse as a flag.
	cmd := exec.CommandContext(ctx, exe, "queue", "--thread="+c.SessionID, "--message="+text)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("codex wake of chat %s: %s queue: %w: %s", c.ChatID, exe, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// codexType types text into the chat's pane as one prompt, once its input is free: ErrInputHeld until then.
func codexType(ctx context.Context, c registry.Chat, text string) error {
	ref := terminal.Ref(c.Terminal)
	backend, err := registry.TerminalFor(ref, proc.Process{PID: c.HostPID, Start: c.HostStart})
	if err == nil {
		err = TypeInput(ctx, Codex{}, backend, ref, text)
	}
	if err != nil {
		return fmt.Errorf("codex wake of chat %s: %w", c.ChatID, err)
	}
	return nil
}

// CodexBeside is the one chat host runs when thread, which no chat holds, has
// no rollout in home: Codex runs such a thread, a side conversation or its own
// work, beside the chat in the chat's process. nil when it has one or host runs
// no one chat.
func CodexBeside(ctx context.Context, reg *registry.Registry, host proc.Process, home, thread string) (*registry.Chat, error) {
	chats, err := reg.OnHost(ctx, "codex", host.PID, host.Start)
	if err != nil || len(chats) != 1 {
		return nil, err
	}
	reader, err := transcript.For("codex")
	if err != nil {
		return nil, err
	}
	if _, err = reader.Locate(home, thread); errors.Is(err, transcript.ErrNotFound) {
		return &chats[0], nil
	}
	return nil, err
}

// Caller is the chat of the thread id in the tool call's _meta. A thread the
// registry has never seen (crosschat loaded mid-session, or a /new) is
// recorded through the door as a Refresh with the host's facts, unless it runs
// beside the host's chat, which then is the caller.
func (Codex) Caller(ctx context.Context, reg *registry.Registry, host proc.Process, meta map[string]any, args map[string]any) (*registry.Chat, error) {
	thread, _ := meta["threadId"].(string)
	if thread == "" {
		return nil, errors.New("codex caller: the tool call's _meta has no threadId")
	}
	c, found, err := reg.BySession(ctx, "codex", thread)
	if err != nil {
		return nil, err
	}
	if found {
		return &c, nil
	}
	home := Codex{}.Home()
	beside, err := CodexBeside(ctx, reg, host, home, thread)
	if err != nil {
		return nil, fmt.Errorf("codex caller: %w", err)
	}
	if beside != nil {
		return beside, nil
	}
	name, err := CodexName(home, thread)
	if err != nil {
		return nil, fmt.Errorf("codex caller: %w", err)
	}
	e := registry.Event{Kind: registry.Refresh, Engine: "codex", SessionID: thread, Home: home}
	if !(Codex{}).SharedServer(host) {
		e.HostPID, e.HostStart = host.PID, host.Start
	}
	if name != "" {
		e.Name, e.NameSource = name, "engine"
	}
	c, err = reg.Record(ctx, e)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// HomeVar is the variable naming a Codex home.
func (Codex) HomeVar() string { return "CODEX_HOME" }

// codexTuning is the model and effort flags of a chat.
func codexTuning(c registry.Chat) []string {
	var out []string
	if c.Model != "" {
		out = append(out, "-m", c.Model)
	}
	if c.Effort != "" {
		out = append(out, "-c", "model_reasoning_effort="+c.Effort)
	}
	return out
}

// codexArgv is {bin} {crosschat's words} {tuning} {the caller's args} and the
// text after "--", so a text starting with "-" is still the prompt. Every
// command gets a thread UUID, never a name: Codex's name lookup is filtered
// by folder and starts a new thread on a miss.
func codexArgv(s launch.Spec, own []string, c registry.Chat, text string) []string {
	argv := append([]string{s.BinOr("codex")}, own...)
	argv = append(argv, codexTuning(c)...)
	argv = append(argv, s.EngineArgs()...)
	if text != "" {
		argv = append(argv, "--", text)
	}
	return argv
}

// codexDir is `-C DIR` for a new session: the launch spec's folder, else the chat's.
func codexDir(c registry.Chat, s launch.Spec) []string {
	dir := s.Dir
	if dir == "" {
		dir = c.Directory
	}
	if dir == "" {
		return nil
	}
	return []string{"-C", dir}
}

// codexScreen is codexArgv for a screen: with --no-daemon, so the chat's
// hooks and MCP child run under its own process, in its own pane, on a server
// of its own where that can be (codexOwned). Codex
// refuses the flag beside --remote and given twice.
func codexScreen(s launch.Spec, own []string, c registry.Chat, text string) []string {
	if !slices.ContainsFunc(s.EngineArgs(), func(a string) bool { return a == "--no-daemon" || a == "--remote" || strings.HasPrefix(a, "--remote=") }) {
		own = append(own, "--no-daemon")
	}
	return codexOwned(codexArgv(s, own, c, text))
}

// Interactive is `codex [-C DIR]` for a pending chat, whose thread id arrives
// with its first hook (rule 8), else `codex resume {thread}`; the prompt
// opens the first turn.
func (Codex) Interactive(c registry.Chat, s launch.Spec, prompt string) (terminal.Command, error) {
	if c.Pending() {
		var own []string
		// A caller's own first arguments may name a folder, which Codex takes once, or resume a thread, which
		// then asks about no other folder; the process starts in the chat's folder either way.
		if len(s.First) == 0 {
			own = codexDir(c, s)
		}
		return terminal.Command{Argv: codexScreen(s, own, c, prompt)}, nil
	}
	return terminal.Command{Argv: codexScreen(s, []string{"resume", c.SessionID}, c, prompt)}, nil
}

// codexExec is the flags every headless run carries: the JSON event stream,
// and no refusal of a folder that is no git repository (a chat lives anywhere).
var codexExec = []string{"--json", "--skip-git-repo-check"}

// Turn is `codex exec --json …` for a pending chat, else `codex exec resume {thread} --json …`.
func (Codex) Turn(c registry.Chat, s launch.Spec, text string) (terminal.Command, error) {
	if text == "" {
		return terminal.Command{}, errors.New("codex turn: no text")
	}
	if c.Pending() {
		return terminal.Command{Argv: codexArgv(s, append(append([]string{"exec"}, codexExec...), codexDir(c, s)...), c, text)}, nil
	}
	return terminal.Command{Argv: codexArgv(s, append([]string{"exec", "resume", c.SessionID}, codexExec...), c, text)}, nil
}

// TurnResult reads the event stream of a headless run: the thread of
// thread.started, the last final_answer message (else the last message), and
// the text of a turn.failed (else of an error event) as the turn's error.
func (Codex) TurnResult(stdout []byte) (sessionID, answer, turnError string, err error) {
	var final, last, failed, errored string
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Message  string `json:"message"`
			Error    struct {
				Message string `json:"message"`
			} `json:"error"`
			Item struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Phase string `json:"phase"`
			} `json:"item"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil {
			continue // a warning line on stdout is not an event
		}
		switch {
		case ev.Type == "thread.started":
			sessionID = ev.ThreadID
		case ev.Type == "item.completed" && ev.Item.Type == "agent_message":
			last = ev.Item.Text
			if ev.Item.Phase == "final_answer" {
				final = ev.Item.Text
			}
		case ev.Type == "turn.failed":
			failed = ev.Error.Message
		case ev.Type == "error":
			errored = ev.Message
		case ev.Type == "turn.completed":
			errored = "" // a retry the turn recovered from
		}
	}
	if sessionID == "" {
		return "", "", "", errors.New("codex turn result: no thread.started event in the output")
	}
	if failed == "" {
		failed = errored
	}
	if failed != "" {
		return sessionID, "", failed, nil
	}
	if final == "" {
		final = last
	}
	return sessionID, final, "", nil
}

// Fork is `codex fork {from}`, as `codex exec fork {from} --json …` when headless.
func (Codex) Fork(from, c registry.Chat, s launch.Spec, headless bool, prompt string) (terminal.Command, error) {
	if from.Pending() {
		return terminal.Command{}, &ErrNoRoute{Engine: "codex", What: "fork " + from.ChatID, Why: "it has no thread yet"}
	}
	if !headless {
		return terminal.Command{Argv: codexScreen(s, []string{"fork", from.SessionID}, c, prompt)}, nil
	}
	if prompt == "" {
		return terminal.Command{}, errors.New("codex fork: a headless fork needs a prompt")
	}
	return terminal.Command{Argv: codexArgv(s, append([]string{"exec", "fork", from.SessionID}, codexExec...), c, prompt)}, nil
}

// Interrupt ends the running turn through the app server that runs the thread;
// with none the verb sends Escape through the chat's terminal. A headless
// turn's runner sends SIGINT to its own process.
func (Codex) Interrupt(ctx context.Context, c registry.Chat) error { return codexInterrupt(ctx, c) }

// Retune sets model and effort of the running thread through its app server;
// with none they are fixed when the process starts, and the caller restarts it.
func (Codex) Retune(ctx context.Context, c registry.Chat, model, effort string) error {
	return codexRetune(ctx, c, model, effort)
}

// Perform runs what the thread's app server has a request for.
func (Codex) Perform(ctx context.Context, c registry.Chat, kind, arg string) error {
	switch kind {
	case "interrupt":
		return codexInterrupt(ctx, c)
	case "command":
		return codexCommand(ctx, c, arg)
	}
	return &ErrNoRoute{Engine: "codex", What: "perform " + kind, Why: "no in-process route"}
}

// Stop is SIGTERM to the host, checked by pid and start time; a headless
// chat has no resident process.
func (Codex) Stop(ctx context.Context, c registry.Chat) error {
	if c.Hosting == registry.HostingHeadless || c.HostPID == 0 {
		return nil
	}
	return proc.Signal(c.HostPID, c.HostStart, syscall.SIGTERM)
}

// codexIndexLockWait bounds the wait for the session index's lock.
var codexIndexLockWait = 5 * time.Second

// Rename names the thread through its app server, which shows it at once; with
// none it appends one whole line, what Codex's own rename writes, to the
// home's session index under its .lock; the thread is named by UUID.
func (Codex) Rename(ctx context.Context, c registry.Chat, name string) error {
	if c.Pending() {
		return &ErrNoRoute{Engine: "codex", What: "rename", Why: "the chat has no thread yet; its first thread takes the name"}
	}
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	if c.Running() {
		err := codexRename(ctx, c, name)
		if noRoute := new(ErrNoRoute); !errors.As(err, &noRoute) {
			return err
		}
	}
	line, err := json.Marshal(map[string]string{"id": c.SessionID, "thread_name": name, "updated_at": time.Now().UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return fmt.Errorf("codex rename of chat %s: %w", c.ChatID, err)
	}
	index := filepath.Join(home, "session_index.jsonl")
	lock, err := os.OpenFile(index+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("codex rename of chat %s: open the index lock: %w", c.ChatID, err)
	}
	defer lock.Close()
	deadline := time.Now().Add(codexIndexLockWait)
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK || time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("codex rename of chat %s: lock %s.lock: %w", c.ChatID, index, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	f, err := os.OpenFile(index, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("codex rename of chat %s: %w", c.ChatID, err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("codex rename of chat %s: write %s: %w", c.ChatID, index, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("codex rename of chat %s: %w", c.ChatID, err)
	}
	return nil
}

// Dialog is Codex's folder-trust, hook-review or update question, or a
// numbered approval choice.
func (Codex) Dialog(screen string) (string, bool) {
	if !saysAny(screen, "Trust this folder?", "Do you trust the contents of this directory?", "Hooks need review", "Update now") && !choosing(screen, "›") {
		return "", false
	}
	return dialogText(screen), true
}

// codexHeldWords are a question's own words and the key hints under a question
// or a promotion that takes Enter.
var codexHeldWords = []string{"Trust this folder?", "Do you trust the contents of this directory?", "Hooks need review", "Update now",
	"esc dismiss", codexPromo, "enter select", "enter to select", "enter to confirm", "Press enter to continue"}

// codexPromo is the hint of a promotion that stays over a live input: typed
// text goes into the input below, and Enter sends that text.
const codexPromo = "type to continue"

// Input is Codex's composer, from its "›": between two rules, or in an older
// Codex between two blank lines. A screen whose last lines hold a dialog shows
// none, whatever it draws where the composer goes; the words in a paragraph of
// Codex's own answer are no dialog. Under a promotion that offers typing, only
// what is drawn below its hint is read: its chosen option wears the composer's
// mark too.
func (Codex) Input(screen string) (string, bool) {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	answer, below := false, 0
	for i, line := range lines {
		answer = strings.HasPrefix(line, "• ") || answer && strings.HasPrefix(line, " ") && strings.TrimSpace(line) != ""
		if i < len(lines)-dialogLines || answer || !saysAny(line, codexHeldWords...) {
			continue
		}
		if !strings.Contains(line, codexPromo) {
			return "", false
		}
		below = i + 1
	}
	screen = strings.Join(lines[below:], "\n")
	edge := func(line string) bool { return strings.TrimSpace(line) == "" || strings.HasPrefix(line, "───") }
	text, shown := boxed(screen, "›", edge, edge)
	// A dialog's chosen option wears the composer's mark and blank lines.
	if numbered.MatchString(text) && choosing(screen, "›") {
		return "", false
	}
	return text, shown
}

// spawnLead is how long before it asks for a thread's tools Codex may have made the thread: 0.7 s was the longest seen.
const spawnLead = 5 * time.Second

// ListsForSubAgent: Codex asks for the tools once for each thread, of one child or of a new one, and names the thread
// only in a call. A sub-agent's rollout exists before Codex asks, and names the chat it works for; a person's new thread
// has none until its first prompt. So a sub-agent made just before, for a chat of this host, is who asks. A new chat
// opened in one process within spawnLead of a sub-agent there is taken for it, and lists no tool.
func (Codex) ListsForSubAgent(ctx context.Context, reg *registry.Registry, host proc.Process, asked time.Time) (bool, error) {
	from := asked.Add(-spawnLead)
	days := []string{from.Format("2006/01/02")}
	if now := time.Now().Format("2006/01/02"); now != days[0] {
		days = append(days, now)
	}
	for _, day := range days {
		dir := filepath.Join(Codex{}.Home(), "sessions", filepath.FromSlash(day))
		files, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, f := range files {
			name := f.Name()
			if !transcript.IsRollout(name) || !threadBorn(name).After(from) {
				continue
			}
			meta, err := transcript.ReadCodexMeta(filepath.Join(dir, name))
			if err != nil {
				return false, err
			}
			if !meta.SubAgent {
				continue
			}
			c, found, err := reg.BySession(ctx, "codex", meta.Root)
			if err != nil {
				return false, err
			}
			// A chat under a shared server records no host.
			if !found || c.HostPID == 0 || c.HostPID == host.PID {
				return true, nil
			}
		}
	}
	return false, nil
}

// threadBorn is the time in the thread id a rollout's name ends with, a version 7 UUID; zero for any other id.
func threadBorn(rollout string) time.Time {
	id := strings.TrimSuffix(rollout, ".jsonl")
	id = strings.ReplaceAll(id[max(0, len(id)-36):], "-", "")
	if len(id) != 32 || id[12] != '7' {
		return time.Time{}
	}
	ms, err := strconv.ParseInt(id[:12], 16, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// FromSubAgent reads the turn metadata Codex puts into every call.
func (Codex) FromSubAgent(meta map[string]any) bool {
	turn, _ := meta["x-codex-turn-metadata"].(map[string]any)
	return turn["thread_source"] == "subagent"
}
