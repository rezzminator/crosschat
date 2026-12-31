package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/rezzminator/crosschat"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// OMP is omp (oh-my-pi): one process shows one session at a time, and an
// extension (omp.js) is the whole route in, as OpenCode's plugin is: lines to
// `crosschat watch` record the chat and carry the waker's injects and ops. Every
// omp crosschat starts loads it by `-e`; it adds nothing to the model's context
// but the messages delivered, so a chat reaches crosschat through its command
// line, which knows the chat by $PI_SESSION_ID.
type OMP struct{}

func (OMP) Name() string { return "omp" }

// HomeVar is PI_CODING_AGENT_DIR: omp's agent directory, which holds its sessions.
func (OMP) HomeVar() string { return "PI_CODING_AGENT_DIR" }

// Home is the agent directory this process's environment gives omp.
func (OMP) Home() string { return ompHome(os.LookupEnv, "") }

// ompHome is the agent directory of an omp with env and, by its --profile flag,
// profile: a named profile's own, else $PI_CODING_AGENT_DIR, else ~/.omp/agent.
// $PI_PROFILE counts only where $OMP_PROFILE is unset: an empty one is no profile.
func ompHome(lookup func(string) (string, bool), profile string) string {
	getenv := func(name string) string { value, _ := lookup(name); return value }
	root := filepath.Join(getenv("HOME"), firstOf(getenv("PI_CONFIG_DIR"), ".omp"))
	if profile == "" {
		var set bool
		if profile, set = lookup("OMP_PROFILE"); !set {
			profile = getenv("PI_PROFILE")
		}
	}
	if profile != "" && profile != "default" {
		return filepath.Join(root, "profiles", profile, "agent")
	}
	return firstOf(getenv("PI_CODING_AGENT_DIR"), filepath.Join(root, "agent"))
}

// Host is the nearest ancestor that runs omp. `crosschat watch` never calls it:
// the extension passes the pid.
func (o OMP) Host(ancestors []proc.Process, _ string) (proc.Process, error) {
	for _, p := range ancestors {
		if o.Candidate(p.Args) {
			return p, nil
		}
	}
	return proc.Process{}, errors.New("omp host: no parent process runs omp")
}

// Refresh changes nothing: the extension's lines are the refresh.
func (OMP) Refresh(context.Context, registry.Chat) (registry.Event, error) {
	return registry.Event{}, nil
}

// Wake always fails: the extension is the only route into an omp session, and
// the waker reaches it as an inject line of `crosschat watch`.
func (OMP) Wake(context.Context, registry.Chat, string) error {
	return errors.New("omp wake: only the omp extension can inject into a session (an inject line of `crosschat watch`)")
}

// Caller is the chat of the session id passed with --caller (meta
// "session_id"), else the one chat host shows.
func (OMP) Caller(ctx context.Context, reg *registry.Registry, host proc.Process, meta map[string]any, _ map[string]any) (*registry.Chat, error) {
	if session, _ := meta["session_id"].(string); session != "" {
		c, found, err := reg.BySession(ctx, "omp", session)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("omp caller: no chat recorded for session %s", session)
		}
		return &c, nil
	}
	chats, err := reg.OnHost(ctx, "omp", host.PID, host.Start)
	if err != nil {
		return nil, err
	}
	if len(chats) != 1 {
		return nil, fmt.Errorf("omp caller: no session id given, and process %d shows %d recorded chats", host.PID, len(chats))
	}
	return &chats[0], nil
}

// OMPSession is the chat session the shell of this process belongs to: what omp
// exports to it, a sub-agent's shell reading as the chat it works for. "" outside omp.
func OMPSession(getenv func(string) string) string {
	return firstOf(transcript.OMPMainSession(getenv("PI_SESSION_FILE")), getenv("PI_SESSION_ID"))
}

// ompShell is what omp sets in its tool shells to keep a command from asking or
// paging. A chat, a terminal server or a worker started from one runs for a
// person, or outlives the shell: it must not inherit them.
var ompShell = map[string]string{
	"CI": "true", "AGENT": "1", "NO_COLOR": "1", "LESS": "FRX", "PAGER": "cat", "GIT_PAGER": "cat", "MANPAGER": "cat",
	"EDITOR": "true", "VISUAL": "true", "GIT_EDITOR": "true", "GIT_SEQUENCE_EDITOR": "true", "GIT_TERMINAL_PROMPT": "0",
	"DEBIAN_FRONTEND": "noninteractive",
}

// LeaveOMPShell takes out of this process's environment what marks it as a
// command of an omp tool shell: omp ends, with the session, what carries
// OMP_BASH_SESSION. PI_SESSION_ID stays: it names the calling chat.
func LeaveOMPShell() error {
	if os.Getenv("OMPCODE") == "" {
		return nil
	}
	errs := errors.Join(os.Unsetenv("OMP_BASH_SESSION"), os.Unsetenv("OMPCODE"), os.Unsetenv("PI_TOOL_CALL_ID"))
	for name, value := range ompShell {
		if os.Getenv(name) == value {
			errs = errors.Join(errs, os.Unsetenv(name))
		}
	}
	return errs
}

// OMPDirectory is a folder omp names, as every other engine names it: omp says
// /tmp for macOS's /private/tmp. A folder that is gone keeps omp's spelling.
func OMPDirectory(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); dir != "" && err == nil {
		return real
	}
	return dir
}

// OMPTitle is a session title as a name: source user for a person's, engine for
// one omp made; no title is no name.
func OMPTitle(title string, renamed bool) (name, source string) {
	switch {
	case title == "":
		return "", ""
	case renamed:
		return title, "user"
	}
	return title, "engine"
}

// ownBinary is the path of this crosschat program.
func ownBinary() (string, error) {
	if Self != "" {
		return Self, nil
	}
	return os.Executable()
}

// LinkedBinary is the program behind self where self is the launcher link beside the omp extension, which a tool call
// of an omp chat runs: that link, written anew by such a run, must not come to name itself.
func LinkedBinary(self string) string {
	if to, err := os.Readlink(self); err == nil && filepath.IsAbs(to) && filepath.Base(filepath.Dir(self)) == "libexec" {
		return to
	}
	return self
}

// ompExtension is the path of omp.js on this machine: the binary's own copy, in
// a folder of the state directory that holds nothing else omp could load, with
// the launcher omp.js runs beside it. A test replaces it.
var ompExtension = func() (string, error) {
	path, err := ompExtensionPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	self, err := ownBinary()
	if err != nil {
		return "", fmt.Errorf("omp extension: find this binary: %w", err)
	}
	libexec := filepath.Join(dir, "libexec")
	if err := os.MkdirAll(libexec, 0o700); err != nil {
		return "", fmt.Errorf("omp extension: %w", err)
	}
	files, err := fs.ReadDir(crosschat.OMPExtension, crosschat.OMPExtensionDir)
	if err != nil {
		return "", fmt.Errorf("omp extension: %w", err)
	}
	for _, f := range files {
		body, err := crosschat.OMPExtension.ReadFile(crosschat.OMPExtensionDir + "/" + f.Name())
		if err != nil {
			return "", fmt.Errorf("omp extension: %w", err)
		}
		to := filepath.Join(dir, f.Name())
		if have, err := os.ReadFile(to); err == nil && bytes.Equal(have, body) {
			continue
		}
		if err := replace(to, func(tmp string) error { return os.WriteFile(tmp, body, 0o600) }); err != nil {
			return "", err
		}
	}
	launcher := filepath.Join(libexec, "crosschat")
	if to, err := os.Readlink(launcher); err == nil && to == self {
		return path, nil
	}
	return path, replace(launcher, func(tmp string) error { return os.Symlink(self, tmp) })
}

// OMPExtension is ompExtension's, for a loader that brings crosschat into an omp crosschat did not start.
func OMPExtension() (string, error) { return ompExtension() }

func ompExtensionPath() (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", fmt.Errorf("omp extension: %w", err)
	}
	return filepath.Join(state, "omp", "omp.js"), nil
}

// replace puts what write makes at a path of its own in the place of path, at
// once: an omp starting meanwhile reads the old one or the new one.
func replace(path string, write func(tmp string) error) error {
	tmp := fmt.Sprintf("%s.%d", path, os.Getpid())
	err := write(tmp)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		if rerr := os.Remove(tmp); !errors.Is(rerr, fs.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
		return fmt.Errorf("omp extension: write %s: %w", path, err)
	}
	return nil
}

// ompRefused are the arguments no omp chat starts with, each with why.
var ompRefused = map[string]string{
	"--system-prompt":          ompOwnContext,
	"--system-prompt-template": ompOwnContext,
	"--append-system-prompt":   ompOwnContext,
	"--skill":                  ompOwnContext,
	"--tools":                  ompOwnContext,
	"--no-tools":               ompNoExtension,
	"--trusted-extension":      ompNoExtension,
}

const (
	ompOwnContext  = "an omp chat keeps the prompt, skills and tools omp gives it"
	ompNoExtension = "omp then loads no extension beside it, and no message could reach the chat"
)

// ompNaming are the arguments that pick the session themselves.
var ompNaming = []string{"--resume", "-r", "--session", "--restore", "--continue", "-c", "--session-id", "--fork", "--no-session",
	"--from-claude", "--from-codex", "--from-agy"}

// ompFlagNames are the flags in args, without their values, up to "--".
func ompFlagNames(args []string) []string {
	var names []string
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		name, _, inline := strings.Cut(args[i], "=")
		if !strings.HasPrefix(name, "-") {
			continue
		}
		names = append(names, name)
		if how := ompFlags[name]; !inline && (how == keep1 || how == drop1) {
			i++ // its value, whatever that looks like
		}
	}
	return names
}

// CheckArguments refuses the arguments of ompRefused, by name.
func (OMP) CheckArguments(args []string) error {
	for _, name := range ompFlagNames(args) {
		if why, refused := ompRefused[name]; refused {
			return &ErrNoRoute{Engine: "omp", What: "start with " + name, Why: why}
		}
	}
	return nil
}

// ompLaunch is {bin} {lead} {session} [--model M] [--thinking E] -e {omp.js}
// {the caller's args} [-- TEXT]: a text after "--" is a prompt whatever it
// starts with.
func ompLaunch(c registry.Chat, s launch.Spec, lead, session []string, text string) (terminal.Command, error) {
	if err := (OMP{}).CheckArguments(s.EngineArgs()); err != nil {
		return terminal.Command{}, err
	}
	extension, err := ompExtension()
	if err != nil {
		return terminal.Command{}, err
	}
	argv := append([]string{s.BinOr("omp")}, lead...)
	if !slices.ContainsFunc(ompFlagNames(s.First), func(n string) bool { return slices.Contains(ompNaming, n) }) {
		argv = append(argv, session...)
	}
	if c.Model != "" {
		argv = append(argv, "--model", c.Model)
	}
	if c.Effort != "" {
		argv = append(argv, "--thinking", c.Effort)
	}
	argv = append(argv, "-e", extension)
	// omp leaves the home folder for a scratch one unless told to stay.
	if dir := firstOf(s.Dir, c.Directory); dir != "" && filepath.Clean(dir) == filepath.Clean(os.Getenv("HOME")) && !slices.Contains(ompFlagNames(s.EngineArgs()), "--allow-home") {
		argv = append(argv, "--allow-home")
	}
	argv = append(argv, s.EngineArgs()...)
	if text != "" {
		argv = append(argv, "--", text)
	}
	env := map[string]string{}
	if c.Name != "" && c.NameSource == "user" { // omp has no flag for a title: the extension sets it
		env["CROSSCHAT_NAME"] = c.Name
	}
	if s.Env["PI_CODING_AGENT_DIR"] != "" { // a profile inherited from this process would win over the chat's home
		for _, name := range []string{"OMP_PROFILE", "PI_PROFILE"} {
			if _, given := s.Env[name]; !given {
				env[name] = ""
			}
		}
	}
	return terminal.Command{Argv: argv, Env: env}, nil
}

// ompSession is the flags naming c's session: the chat id, a UUID, for a new
// one, else that session resumed. omp writes a session's file with its first
// answer: one that has none is named again, as omp resumes only what it finds.
func ompSession(c registry.Chat) []string {
	if c.Pending() {
		return []string{"--session-id", c.ChatID}
	}
	if id, err := uuid.Parse(c.SessionID); err == nil && id.String() == c.SessionID && (c.Unprompted() || ompUnsaved(c)) {
		return []string{"--session-id", c.SessionID}
	}
	return []string{"--resume", c.SessionID}
}

// ompUnsaved reports whether c's session has no file, neither the recorded one
// nor another in its home.
func ompUnsaved(c registry.Chat) bool {
	c.Home = firstOf(c.Home, OMP{}.Home())
	reader, err := transcript.For("omp")
	if err == nil {
		_, err = reader.Open(c)
	}
	return errors.Is(err, transcript.ErrNotFound)
}

// Interactive is `omp --session-id {chat id} ... [-- PROMPT]` for a pending
// chat, else `omp --resume {session} ...`.
func (OMP) Interactive(c registry.Chat, s launch.Spec, prompt string) (terminal.Command, error) {
	return ompLaunch(c, s, nil, ompSession(c), prompt)
}

// Turn is `omp -p --mode json {session} ... -- TEXT`.
func (OMP) Turn(c registry.Chat, s launch.Spec, text string) (terminal.Command, error) {
	if text == "" {
		return terminal.Command{}, errors.New("omp turn: no text")
	}
	return ompLaunch(c, s, []string{"-p", "--mode", "json"}, ompSession(c), text)
}

// Fork is `omp --fork {from} --session-id {chat id} ...`, as a turn on prompt
// when headless.
func (OMP) Fork(from, c registry.Chat, s launch.Spec, headless bool, prompt string) (terminal.Command, error) {
	if from.Pending() {
		return terminal.Command{}, &ErrNoRoute{Engine: "omp", What: "fork " + from.ChatID, Why: "it has no session yet"}
	}
	var lead []string
	if headless {
		if prompt == "" {
			return terminal.Command{}, errors.New("omp fork: a headless fork needs a prompt")
		}
		lead = []string{"-p", "--mode", "json"}
	}
	return ompLaunch(c, s, lead, []string{"--fork", from.SessionID, "--session-id", c.ChatID}, prompt)
}

// TurnResult reads the JSON lines of a turn: the session of its header, and the
// last message the model ended, which omp prints whole; an attempt that failed
// and was tried again comes before it.
func (OMP) TurnResult(stdout []byte) (sessionID, answer, turnError string, err error) {
	type event struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Message struct {
			Role         string          `json:"role"`
			StopReason   string          `json:"stopReason"`
			ErrorMessage string          `json:"errorMessage"`
			Content      json.RawMessage `json:"content"`
		} `json:"message"`
	}
	r := bufio.NewReader(bytes.NewReader(stdout)) // no Scanner: a line holds a whole message and has no bound
	seen, ended := false, false
	for more := true; more; {
		line, rerr := r.ReadBytes('\n')
		more = rerr == nil
		var ev event
		if json.Unmarshal(line, &ev) != nil || ev.Type == "" {
			continue // a line that is no event (a warning)
		}
		seen = true
		if ev.Type == "session" {
			sessionID = firstOf(sessionID, ev.ID)
		}
		if ev.Type != "message_end" || ev.Message.Role != transcript.RoleAssistant {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(ev.Message.Content, &blocks); err != nil {
			return "", "", "", fmt.Errorf("omp turn result: an answer's content: %w", err)
		}
		ended, answer, turnError = true, "", ""
		for _, b := range blocks {
			if b.Type == "text" {
				answer += b.Text
			}
		}
		switch ev.Message.StopReason {
		case "error":
			turnError = firstOf(ev.Message.ErrorMessage, "the turn ended in an error")
		case "aborted":
			turnError = firstOf(ev.Message.ErrorMessage, "the turn was interrupted before it answered")
		}
	}
	switch {
	case !seen:
		return "", "", "", errors.New("omp turn result: no JSON event in the output")
	case !ended:
		turnError = "the turn ended with no answer"
	}
	return sessionID, answer, turnError, nil
}

// ompOp asks the extension of c's process to run op kind. A chat with no
// session yet, no screen process or no running host has no route, said at once
// rather than after the op's unanswered wait.
func ompOp(ctx context.Context, c registry.Chat, kind, arg string) error {
	if c.Pending() || !c.Running() || c.Hosting != registry.HostingPane {
		return &ErrNoRoute{Engine: "omp", What: kind, Why: "only a running session on a screen has a route"}
	}
	return ask(ctx, c.ChatID, kind, arg)
}

// Interrupt is op interrupt: the extension aborts the turn and acks once the
// session is idle.
func (OMP) Interrupt(ctx context.Context, c registry.Chat) error {
	return ompOp(ctx, c, "interrupt", "")
}

// Rename is op rename: the extension sets the session's title. A chat that runs
// on no screen takes its name at its next start.
func (OMP) Rename(ctx context.Context, c registry.Chat, name string) error {
	return ompOp(ctx, c, "rename", name)
}

// ompEfforts are omp's thinking levels.
var ompEfforts = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max", "persistent", "auto"}

// Retune is op retune: the extension sets the session's model and thinking
// level. Where it cannot, the caller restarts the chat with them.
func (OMP) Retune(ctx context.Context, c registry.Chat, model, effort string) error {
	if effort != "" && !slices.Contains(ompEfforts, effort) {
		return fmt.Errorf("omp retune: %q is no thinking level (want %s)", effort, strings.Join(ompEfforts, ", "))
	}
	arg, err := json.Marshal(struct {
		Model  string `json:"model,omitempty"`
		Effort string `json:"effort,omitempty"`
	}{model, effort})
	if err != nil {
		return fmt.Errorf("omp retune: %w", err)
	}
	if err := ompOp(ctx, c, "retune", string(arg)); err != nil {
		return &ErrNoRoute{Engine: "omp", What: "retune", Why: err.Error()}
	}
	return nil
}

// Stop is op stop (omp's own exit), SIGTERM to the process when the op goes
// unanswered or its mode has no exit to ask for. A process that shows another
// session is not c's to stop.
func (OMP) Stop(ctx context.Context, c registry.Chat) error {
	if c.Hosting == registry.HostingHeadless || c.HostPID == 0 {
		return nil // no process of its own
	}
	err := ask(ctx, c.ChatID, "stop", "")
	if err == nil || !proc.Alive(c.HostPID, c.HostStart) {
		return nil
	}
	if strings.Contains(err.Error(), ErrOtherSession.Error()) { // the op's row brings an error as its text
		return fmt.Errorf("omp stop: %w", err)
	}
	jsonlog.Error("omp", "stop op unanswered: SIGTERM", "chat", c.ChatID, "host_pid", c.HostPID, "error", err.Error())
	return proc.Signal(c.HostPID, c.HostStart, syscall.SIGTERM)
}
