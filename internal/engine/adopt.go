package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// Running is one live process with what it was started with.
type Running struct {
	proc.Process
	Env map[string]string
	Dir string // the folder it works in, "" when it could not be read
}

// Found is the chat a process runs: an event of Kind 0 naming its session and
// what the process says of it, and how the process was started.
type Found struct {
	Event  registry.Event
	Launch launch.Spec
}

// Adopter reads the chat of a process no hook reported: one that was running
// before crosschat was installed.
type Adopter interface {
	// Candidate reports whether args may be the engine's; it only spares
	// Adopt the processes that cannot be.
	Candidate(args []string) bool
	// Adopt names p's session: ErrNotAChat when p is no interactive chat,
	// ErrNoSession when it is one whose session cannot be told yet: with a
	// Found that names its engine when it is a new chat before its first prompt.
	Adopt(p Running) (Found, error)
}

// ErrNotAChat is a process that runs no interactive chat of the engine.
var ErrNotAChat = errors.New("not an interactive chat")

// ErrNoSession is an interactive engine process whose session cannot be told.
var ErrNoSession = errors.New("its session cannot be told yet")

// arity is how one flag of an engine is read off a running process's command
// line: how many words it takes, and whether a restart keeps it.
type arity int

const (
	keep0    arity = iota + 1 // kept, takes no word
	keep1                     // kept, takes one word
	keepOpt                   // kept, takes a word when one follows
	keepMany                  // kept, takes every word up to the next flag
	drop0                     // the same four, not kept: the flag names the
	drop1                     // session, the prompt or what the chat's own
	dropOpt                   // columns hold (model, effort, name)
	dropMany
)

// commandLine is an engine command line taken apart.
type commandLine struct {
	own   []string          // the flags a restart keeps
	taken map[string]string // the value of each dropped flag
	words []string          // the words no flag took: a subcommand, a prompt
}

// readArgs takes args (without the program) apart by flags. A prompt must
// never be kept, or a restart would send it again: a flag flags does not know
// is kept only when no bare word follows it.
func readArgs(args []string, flags map[string]arity) commandLine {
	c := commandLine{taken: map[string]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			c.words = append(c.words, args[i+1:]...)
			break
		}
		if len(a) < 2 || a[0] != '-' {
			c.words = append(c.words, a)
			continue
		}
		name, value, inline := a, "", false
		if strings.HasPrefix(a, "--") {
			name, value, inline = strings.Cut(a, "=")
		} else if len(a) > 2 {
			name, value, inline = a[:2], strings.TrimPrefix(a[2:], "="), true
		}
		how, known := flags[name]
		end := i + 1 // past the words the flag takes
		for !inline && end < len(args) && !strings.HasPrefix(args[end], "-") {
			if how == keep0 || how == drop0 {
				break
			}
			end++
			if how != keepMany && how != dropMany {
				break
			}
		}
		// a one-word flag takes its word even when that starts with a dash
		if (how == keep1 || how == drop1) && !inline && end == i+1 && end < len(args) {
			end++
		}
		if !inline && end > i+1 {
			value = args[i+1]
		}
		switch {
		case how >= drop0:
			c.taken[name] = value
		case known || end == i+1:
			c.own = append(c.own, args[i:end]...)
		default:
			c.words = append(c.words, args[i+1:end]...)
		}
		i = end - 1
	}
	return c
}

// launchEnv is the part of env a restart needs: the variables with one of
// prefixes, but for those the engine sets for one process.
func launchEnv(env map[string]string, prefixes, perProcess []string) map[string]string {
	out := map[string]string{}
	for k, v := range env {
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(k, p) }) && !slices.Contains(perProcess, k) {
			out[k] = v
		}
	}
	return out
}

// homeIn is the engine home a process with env uses: the variable's, else
// under its HOME.
func homeIn(env map[string]string, variable, under string) string {
	if dir := env[variable]; dir != "" {
		return dir
	}
	return filepath.Join(env["HOME"], under)
}

// claudeFlags are Claude Code's flags (2.1.354).
var claudeFlags = map[string]arity{
	"-c": drop0, "--continue": drop0, "-r": dropOpt, "--resume": dropOpt, "--session-id": drop1, "--fork-session": drop0,
	"--from-pr": dropOpt, "--teleport": dropOpt, "--cloud": dropOpt, "--tmux": drop0, "-w": dropOpt, "--worktree": dropOpt,
	"--bg": drop0, "--background": drop0, "-n": drop1, "--name": drop1, "--model": drop1, "--effort": drop1,
	"--add-dir": keepMany, "--agent": keep1, "--agents": keep1, "--allow-account-switch": keep0,
	"--allow-dangerously-skip-permissions": keep0, "--allowedTools": keepMany, "--allowed-tools": keepMany,
	"--append-system-prompt": keep1, "--append-system-prompt-file": keep1, "--autocompact": keep1, "--ax-screen-reader": keep0,
	"--bare": keep0, "--betas": keepMany, "--brief": keep0, "--chrome": keep0, "--dangerously-skip-permissions": keep0,
	"-d": keepOpt, "--debug": keepOpt, "--debug-file": keep1, "--disable-slash-commands": keep0,
	"--disallowedTools": keepMany, "--disallowed-tools": keepMany, "--environment": keep1,
	"--exclude-dynamic-system-prompt-sections": keep0, "--fallback-model": keep1, "--file": dropMany, "--ide": keep0,
	"--mcp-config": keepMany, "--no-chrome": keep0, "--permission-mode": keep1, "--plugin-dir": keep1, "--plugin-url": keep1,
	"--prompt-suggestions": keepOpt, "--remote-control": keepOpt, "--remote-control-session-name-prefix": keep1,
	"--restricted": keep0, "--safe-mode": keep0, "--setting-sources": keep1, "--settings": keep1, "--strict-mcp-config": keep0,
	"--system-prompt": keep1, "--system-prompt-file": keep1, "--system-prompt-snapshot": keep1, "--tools": keepMany, "--verbose": keep0,
}

// claudeProcessEnv are the variables Claude Code sets for its own children.
var claudeProcessEnv = []string{"CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SSE_PORT"}

// Candidate is any command line that names claude: the binary may be a
// version file or a script of node.
func (Claude) Candidate(args []string) bool {
	return slices.ContainsFunc(args[:min(2, len(args))], func(a string) bool { return strings.Contains(a, "claude") })
}

// Adopt reads the process's sessions file. One a dead process left behind
// under the same pid is older than p.
func (Claude) Adopt(p Running) (Found, error) {
	home := homeIn(p.Env, "CLAUDE_CONFIG_DIR", ".claude")
	s, err := ReadClaudeSession(home, p.PID)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && s.Kind != "" && s.Kind != "interactive") {
		return Found{}, ErrNotAChat
	}
	if err != nil {
		return Found{}, err
	}
	began, err := proc.StartedAt(p.Start)
	if err != nil {
		return Found{}, err
	}
	if s.StartedAt != 0 && time.UnixMilli(s.StartedAt).Before(began.Add(-startSlack)) {
		return Found{}, ErrNotAChat
	}
	if s.SessionID == "" {
		return Found{}, ErrNoSession
	}
	line := readArgs(p.Args[1:], claudeFlags)
	e := registry.Event{Engine: "claude", SessionID: s.SessionID, Home: home, Directory: s.Cwd, Wake: s.MessagingSocketPath,
		Model: line.taken["--model"], Effort: line.taken["--effort"], BornAt: s.StartedAt}
	e.Name, e.NameSource = ClaudeName(s)
	e.State = claudeState(s.Status)
	if e.State == registry.StateWaiting {
		e.WaitingFor = s.WaitingFor
	}
	return Found{e, launch.Spec{Args: line.own, Dir: p.Dir,
		Env: launchEnv(p.Env, []string{"CLAUDE_", "ANTHROPIC_", "ENABLE_PROMPT_CACHING_", "FORCE_PROMPT_CACHING_"}, claudeProcessEnv)}}, nil
}

// startSlack is how far a process's start time and an engine's own record of
// it may differ.
const startSlack = 5 * time.Second

// codexFlags are Codex's interactive flags (its resume and fork too).
var codexFlags = map[string]arity{
	"-c": keep1, "--config": keep1, "--enable": keep1, "--disable": keep1, "--remote": keep1, "--remote-auth-token-env": keep1,
	"--strict-config": keep0, "--cloud": drop0, "--env": keep1, "-i": dropMany, "--image": dropMany, "-m": drop1, "--model": drop1,
	"--oss": keep0, "--local-provider": keep1, "-p": keep1, "--profile": keep1, "-s": keep1, "--sandbox": keep1,
	"--approve-for-me": keep0, "--full-auto": keep0, "--dangerously-bypass-approvals-and-sandbox": keep0, "--yolo": keep0,
	"--dangerously-bypass-hook-trust": keep0, "-C": drop1, "--cd": drop1, "--worktree": drop0, "--add-dir": keep1,
	"-a": keep1, "--ask-for-approval": keep1, "--search": keep0, "--no-alt-screen": keep0, "--no-daemon": keep0,
	"--last": drop0, "--all": drop0,
}

// codexCommands are the subcommands that open no chat; any other first word
// is resume, fork or a prompt.
var codexCommands = []string{"agents", "exec", "e", "review", "login", "logout", "mcp", "mcp-server", "plugin", "app-server", "app",
	"remote-control", "completion", "update", "doctor", "sandbox", "debug", "apply", "a", "cloud", "queue", "archive", "delete",
	"migrate-rollouts", "migrate-nfs-db", "unarchive", "exec-server", "features", "help"}

// Candidate is a process whose program is named codex, as in Host.
func (Codex) Candidate(args []string) bool { return len(args) > 0 && filepath.Base(args[0]) == "codex" }

// Adopt names the thread of an interactive codex: the rollout it writes,
// else the one its command line resumes, else the thread its home says began
// in its folder since it started, when there is just one, asking the
// background server for one that had no prompt yet. Under --no-daemon its
// threads are its own: one that holds no rollout has had no prompt yet.
func (c Codex) Adopt(p Running) (Found, error) {
	args := p.Args[1:]
	if codexOwnServer(p.Args) {
		if args = codexScreenArgs(p.Env); args == nil {
			return Found{}, ErrNotAChat // it does not say which screen it serves
		}
	}
	line := readArgs(args, codexFlags)
	verb := ""
	if len(line.words) > 0 {
		verb = line.words[0]
	}
	if slices.Contains(codexCommands, verb) || codexOnOwnServer(p.Args) {
		return Found{}, ErrNotAChat
	}
	home := homeIn(p.Env, "CODEX_HOME", ".codex")
	dir := codexFolder(line, p.Dir)
	thread, path, told, err := codexHeld(p.PID)
	if err != nil {
		return Found{}, err
	}
	if thread == "" && verb == "resume" {
		thread = c.Resumed(p.Process)
	}
	ownDaemon, unstarted := slices.Contains(line.own, "--no-daemon"), false
	if thread == "" && told && ownDaemon {
		unstarted = true
	} else if thread == "" {
		began, err := proc.StartedAt(p.Start)
		if err != nil {
			return Found{}, err
		}
		ids, err := transcript.CodexThreads(home, dir, began.Add(-startSlack))
		if err != nil {
			return Found{}, err
		}
		if len(ids) == 0 && !ownDaemon {
			fresh, err := codexFresh(home, dir, began.Add(-startSlack))
			if err != nil {
				return Found{}, fmt.Errorf("%w: %w", ErrNoSession, err)
			}
			if fresh != "" {
				ids = []string{fresh}
			}
		}
		switch {
		case len(ids) == 0 && ownDaemon:
			unstarted = true
		case len(ids) != 1:
			return Found{}, fmt.Errorf("%w: %d threads began in %s since it started", ErrNoSession, len(ids), dir)
		default:
			if err := c.alone(p.PID, dir, home); err != nil {
				return Found{}, err
			}
			thread = ids[0]
		}
	}
	if unstarted && !codexOpensEmpty(line) {
		return Found{}, fmt.Errorf("%w: it shows no chat of its own yet", ErrNoSession)
	}
	e := registry.Event{Engine: "codex", SessionID: thread, Home: home, TranscriptPath: path, Model: firstOf(line.taken["-m"], line.taken["--model"])}
	if !unstarted {
		name, err := CodexName(home, thread)
		if err != nil {
			return Found{}, err
		}
		if name != "" {
			e.Name, e.NameSource = name, "engine"
		}
	}
	var own []string
	for i := 0; i < len(line.own); i++ {
		// the effort lives in the chat's own column, which codexTuning passes
		flag, pair, words := line.own[i], "", 0
		switch {
		case (flag == "-c" || flag == "--config") && i+1 < len(line.own):
			pair, words = line.own[i+1], 1
		case strings.HasPrefix(flag, "--config="):
			pair = strings.TrimPrefix(flag, "--config=")
		case strings.HasPrefix(flag, "-c"):
			pair = strings.TrimPrefix(flag[2:], "=")
		}
		if v, ok := strings.CutPrefix(pair, "model_reasoning_effort="); ok {
			e.Effort = strings.Trim(v, `"`)
			i += words
			continue
		}
		own = append(own, line.own[i])
	}
	if unstarted {
		err = fmt.Errorf("%w: it has had no prompt yet", ErrNoSession)
	}
	return Found{e, launch.Spec{Args: own, Dir: dir, Env: launchEnv(p.Env, []string{"CODEX_", "OPENAI_"}, []string{"CODEX_THREAD_ID"})}}, err
}

// codexScreenArgs are the arguments of the screen a server of its own runs
// for, from that server's environment; nil when that does not tell them.
func codexScreenArgs(env map[string]string) []string {
	var args []string
	if json.Unmarshal([]byte(env[codexScreenVar]), &args) != nil {
		return nil
	}
	return args
}

// codexOnOwnServer reports whether args are the screen half of such a chat,
// whose process is the server.
func codexOnOwnServer(args []string) bool {
	at := slices.Index(args, "--remote")
	return at >= 0 && at+1 < len(args) && strings.HasPrefix(args[at+1], "unix://") && strings.HasPrefix(filepath.Base(args[at+1]), codexOwnPrefix)
}

// codexOpensEmpty reports whether a codex started with line shows a chat that
// waits for a prompt: neither the picker of a bare resume or fork, nor a chat
// whose command line brings its prompt.
func codexOpensEmpty(line commandLine) bool {
	if len(line.words) == 0 {
		return true
	}
	if verb := line.words[0]; verb != "resume" && verb != "fork" {
		return false
	}
	if _, last := line.taken["--last"]; last {
		return len(line.words) == 1
	}
	return len(line.words) == 2 && uuid.Validate(line.words[1]) == nil
}

// codexFolder is the folder a codex started in cwd works in: its -C, else cwd.
func codexFolder(line commandLine, cwd string) string {
	return in(cwd, firstOf(line.taken["-C"], line.taken["--cd"]))
}

// in is path as a process working in cwd reads it; cwd for no path.
func in(cwd, path string) string {
	switch {
	case path == "":
		return cwd
	case filepath.IsAbs(path): // folders are compared as text
		return filepath.Clean(path)
	}
	return filepath.Join(cwd, path)
}

// alone is nil when no other screen of home could hold the thread folder dir
// shows: one that neither writes a rollout nor resumes a thread by id.
func (c Codex) alone(self int, dir, home string) error {
	return alone(self, dir, c.Candidate, func(p Running) (bool, error) {
		line := readArgs(p.Args[1:], codexFlags)
		verb := ""
		if len(line.words) > 0 {
			verb = line.words[0]
		}
		if slices.Contains(codexCommands, verb) || codexOnOwnServer(p.Args) || homeIn(p.Env, "CODEX_HOME", ".codex") != home || codexFolder(line, p.Dir) != dir {
			return false, nil
		}
		thread, _, _, err := codexHeld(p.PID)
		return thread == "" && (verb != "resume" || c.Resumed(p.Process) == ""), err
	})
}

// alone is nil when rival accepts no other live process candidate takes: a
// store names no process, so two screens of a folder leave its newest session
// anyone's. A process that cannot be read leaves it unknown too.
func alone(self int, dir string, candidate func([]string) bool, rival func(Running) (bool, error)) error {
	procs, err := proc.Matching(candidate)
	if err != nil {
		return err
	}
	for _, q := range procs {
		if q.PID == self || proc.Forked(q) {
			continue
		}
		other := Running{Process: q}
		var could bool
		if other.Env, err = proc.Env(q.PID); err == nil {
			if other.Dir, err = proc.Dir(q.PID); err == nil {
				could, err = rival(other)
			}
		}
		if err != nil && proc.Alive(q.PID, q.Start) {
			return fmt.Errorf("%w: another screen, process %d, cannot be read: %w", ErrNoSession, q.PID, err)
		}
		if err == nil && could {
			return fmt.Errorf("%w: process %d runs in %s too", ErrNoSession, q.PID, dir)
		}
	}
	return nil
}

// codexHeld is the person's thread whose rollout pid holds open for writing,
// the one written last, and that rollout; "" when it writes none, as before the
// first prompt or when a shared app server runs its threads; told is false when
// this system does not tell. A rollout only read is another thread's: a starting
// Codex reads old ones for its yearly recap.
func codexHeld(pid int) (thread, path string, told bool, err error) {
	files, err := proc.WrittenFiles(pid)
	if errors.Is(err, errors.ErrUnsupported) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	var newest time.Time
	for _, f := range files {
		if !transcript.IsRollout(f) {
			continue
		}
		meta, err := transcript.ReadCodexMeta(f)
		if err != nil {
			return "", "", false, err
		}
		info, err := os.Stat(f)
		if err != nil {
			return "", "", false, err
		}
		if !meta.SubAgent && (thread == "" || info.ModTime().After(newest)) {
			thread, path, newest = meta.Thread, f, info.ModTime()
		}
	}
	return thread, path, true, nil
}

// openCodeFlags are OpenCode's flags on its screen command.
var openCodeFlags = map[string]arity{
	"-m": drop1, "--model": drop1, "-c": drop0, "--continue": drop0, "-s": drop1, "--session": drop1, "--fork": drop0, "--prompt": drop1,
	"--print-logs": keep0, "--log-level": keep1, "--pure": keep0, "--port": keep1, "--hostname": keep1, "--mdns": keep0,
	"--mdns-domain": keep1, "--cors": keepMany, "--agent": keep1, "--auto": keep0, "--mini": keep0, "--no-replay": keep0, "--replay-limit": keep1,
}

// openCodeCommands are the subcommands that open no chat of this machine's store.
var openCodeCommands = []string{"completion", "acp", "mcp", "attach", "run", "debug", "providers", "auth", "agent", "upgrade", "uninstall",
	"serve", "web", "models", "stats", "export", "import", "github", "pr", "session", "plugin", "plug", "db"}

// Candidate is a process whose program is named opencode.
func (OpenCode) Candidate(args []string) bool {
	return len(args) > 0 && filepath.Base(args[0]) == "opencode"
}

// Adopt names the session an OpenCode screen was opened on, else the one of
// its folder used last since it started: the store does not say which session
// a screen shows.
func (o OpenCode) Adopt(p Running) (Found, error) {
	line := readArgs(p.Args[1:], openCodeFlags)
	dir, chat := openCodeFolder(line, p.Dir)
	if !chat {
		return Found{}, ErrNotAChat
	}
	home := openCodeHome(p.Env)
	began, err := proc.StartedAt(p.Start)
	if err != nil {
		return Found{}, err
	}
	s, err := transcript.FindOpenCodeSession(home, firstOf(line.taken["-s"], line.taken["--session"]), dir, began.Add(-startSlack))
	if errors.Is(err, transcript.ErrNotFound) {
		return Found{}, fmt.Errorf("%w: %w", ErrNoSession, err)
	}
	if err != nil {
		return Found{}, err
	}
	if firstOf(line.taken["-s"], line.taken["--session"]) == "" {
		err := alone(p.PID, dir, o.Candidate, func(q Running) (bool, error) {
			other := readArgs(q.Args[1:], openCodeFlags)
			folder, chat := openCodeFolder(other, q.Dir)
			return chat && folder == dir && openCodeHome(q.Env) == home && firstOf(other.taken["-s"], other.taken["--session"]) == "", nil
		})
		if err != nil {
			return Found{}, err
		}
	}
	e := registry.Event{Engine: "opencode", SessionID: s.ID, Home: home, Directory: s.Directory, Model: firstOf(line.taken["-m"], line.taken["--model"])}
	e.Name, e.NameSource = OpenCodeTitle(s.Title)
	return Found{e, launch.Spec{Args: line.own, Dir: dir, Env: launchEnv(p.Env, []string{"OPENCODE_"}, nil)}}, nil
}

// openCodeFolder is the folder an OpenCode screen started in cwd works in: its
// project argument, else cwd. false for a subcommand, which opens no chat.
func openCodeFolder(line commandLine, cwd string) (string, bool) {
	if len(line.words) == 0 {
		return cwd, true
	}
	return in(cwd, line.words[0]), !slices.Contains(openCodeCommands, line.words[0])
}

func openCodeHome(env map[string]string) string {
	if home := env["OPENCODE_CONFIG_DIR"]; home != "" {
		return home
	}
	return filepath.Join(homeIn(env, "XDG_CONFIG_HOME", ".config"), "opencode")
}

// openCodePlaceholder opens the title OpenCode gives a session until it names it.
const openCodePlaceholder = "New session - "

// OpenCodeTitle is a session title as a name: source auto while OpenCode's
// placeholder title holds, else engine; no title is no name.
func OpenCodeTitle(title string) (name, source string) {
	switch {
	case title == "":
		return "", ""
	case strings.HasPrefix(title, openCodePlaceholder):
		return title, "auto"
	}
	return title, "engine"
}

// ompFlags are omp's flags on its screen command (19.8.16).
var ompFlags = map[string]arity{
	"-r": dropOpt, "--resume": dropOpt, "--session": dropOpt, "--restore": dropOpt, "--fork": drop1, "--session-id": drop1, "-c": drop0,
	"--continue": drop0, "--from-claude": drop0, "--from-codex": drop0, "--from-agy": drop0, "--no-session": keep0, "--goal": drop1,
	"--model": drop1, "--thinking": drop1, "--cwd": drop1, "-p": drop0, "--print": drop0, "--mode": drop1, "--export": drop1, "--alias": drop1,
	"--smol": keep1, "--slow": keep1, "--plan": keep1, "--preset": keep1, "--prewalk": keep0, "--no-prewalk": keep0, "--prewalk-into": keep1,
	"--plan-yolo": keep0, "--plan-yolo-into": keep1, "--provider": keep1, "--api-key": keep1, "--provider-session-id": drop1, "--prompt-cache-key": keep1,
	"--system-prompt": keep1, "--system-prompt-template": keep1, "--append-system-prompt": keep1, "--agent-name": keep1, "--allow-home": keep0,
	"--untrusted-project": keep0, "--profile": keep1, "--config": keep1, "--add-dir": keep1, "--session-dir": keep1, "--models": keep1,
	"--no-tools": keep0, "--no-judge": keep0, "--no-spotlight": keep0, "--offline": keep0, "--no-lsp": keep0, "--no-pty": keep0, "--tools": keep1,
	"--service-tier": keep1, "--hide-thinking": keep0, "--advisor": keep0, "--wait-async": keep0, "--external-thinking": keep0, "--hook": keep1,
	"-e": keep1, "--extension": keep1, "--trusted-extension": keep1, "--plugin-dir": keep1, "--no-extensions": keep0, "--no-skills": keep0,
	"--skills": keep1, "--skill": keep1, "--only-mcp": keep1, "--no-rules": keep0, "--no-context-files": keep0, "--no-title": keep0,
	"--spinner-interval": keep1, "--max-fps": keep1, "--motion": keep1, "--prepaint": keep1, "--no-ui": keep0, "--print-thoughts": keep0,
	"--max-time": keep1, "--output-schema": keep1, "--output-schema-mode": keep1, "--warn-cost": keep1, "--max-cost": keep1, "--auto-approve": keep0,
	"--approval-mode": keep1,
}

// ompCommands are the subcommands that open no chat on this process's screen.
var ompCommands = []string{"acp", "agents", "anonymize", "auth", "auth-broker", "auth-gateway", "bash", "bench", "browser-relay", "cleanse",
	"clip", "collab", "commit", "completions", "compress", "config", "debug", "dry-balance", "find", "gallery", "gc", "git", "grep", "grievances",
	"help", "if-bench", "images", "install", "join", "login", "models", "mv", "play", "plugin", "predict", "ps", "read", "render", "render-system",
	"say", "search", "secrets", "session", "setup", "sh", "share", "shell", "size-bench", "skill", "spot", "ssh", "stats", "stream", "tiny-models",
	"token", "toks", "ttsr", "update", "usage", "wm-bench", "worktree", "zsh"}

// ompProcessEnv are the variables omp sets for the commands of one session or process.
var ompProcessEnv = []string{"PI_SESSION_ID", "PI_SESSION_FILE", "PI_TOOL_CALL_ID", "PI_TERMINAL_OWNER_PID", "OMP_BASH_SESSION",
	"PI_TOUCH_HOOK", "PI_TOUCH_ID", "PI_TOUCH_SOCK", "PI_TOUCH_SYNC"}

// ompArgs are the arguments of an omp process, nil when args are not one's: it
// runs as omp, or as a script of bun. Any other program may take a word omp.
func ompArgs(args []string) []string {
	if len(args) > 1 && filepath.Base(args[0]) == "bun" {
		args = args[1:]
	}
	if len(args) == 0 || filepath.Base(args[0]) != "omp" {
		return nil
	}
	return args[1:]
}

// Candidate is a process whose program is named omp, none of omp's own workers.
func (OMP) Candidate(args []string) bool {
	own := ompArgs(args)
	return own != nil && (len(own) == 0 || !strings.HasPrefix(own[0], "__omp"))
}

// Adopt names the session omp notes as the one its terminal shows, kept up to
// date as the screen moves to another. One started with --no-session keeps none.
func (o OMP) Adopt(p Running) (Found, error) {
	args := ompArgs(p.Args)
	if len(args) > 0 && args[0] == "launch" {
		args = args[1:]
	}
	line := readArgs(args, ompFlags)
	_, short := line.taken["-p"]
	_, long := line.taken["--print"]
	if short || long || line.taken["--mode"] != "" && line.taken["--mode"] != "text" || line.taken["--export"] != "" || slices.Contains(line.own, "--no-session") ||
		len(line.words) > 0 && slices.Contains(ompCommands, line.words[0]) {
		return Found{}, ErrNotAChat
	}
	profile := ""
	for i, a := range line.own {
		if v, ok := strings.CutPrefix(a, "--profile="); ok {
			profile = v
		} else if a == "--profile" && i+1 < len(line.own) {
			profile = line.own[i+1]
		}
	}
	home := ompHome(func(k string) (string, bool) { v, set := p.Env[k]; return v, set }, profile)
	file, dir, err := o.shown(p, line, home)
	if err != nil {
		return Found{}, err
	}
	e := registry.Event{Engine: "omp", SessionID: transcript.OMPSessionOf(file), Home: home, Directory: OMPDirectory(dir),
		Model: line.taken["--model"], Effort: line.taken["--thinking"]}
	meta, err := transcript.ReadOMPMeta(file)
	switch {
	case err == nil:
		e.SessionID, e.TranscriptPath = meta.Session, file
		e.Name, e.NameSource = OMPTitle(meta.Title, meta.Renamed)
	case !errors.Is(err, fs.ErrNotExist): // omp writes the file with the first answer
		return Found{}, err
	}
	if e.SessionID == "" {
		return Found{}, fmt.Errorf("%w: its terminal's session file %s names none", ErrNoSession, file)
	}
	return Found{e, launch.Spec{Args: withoutOwnExtension(line.own), Dir: in(p.Dir, line.taken["--cwd"]),
		Env: launchEnv(p.Env, []string{"PI_", "OMP_"}, ompProcessEnv)}}, nil
}

// ompSettle is how long a starting omp may take to note its session: until
// then its terminal's note may be an earlier omp's.
const ompSettle = 15 * time.Second

// ompNames reports whether line opens the session of file, by its path or by
// the start of its id or of its file's name, as omp takes one.
func ompNames(line commandLine, file string) bool {
	named := firstOf(line.taken["-r"], line.taken["--resume"], line.taken["--session"], line.taken["--restore"], line.taken["--session-id"])
	if named == "" {
		return false
	}
	named = strings.ToLower(strings.TrimSuffix(filepath.Base(named), ".jsonl"))
	name := strings.ToLower(strings.TrimSuffix(filepath.Base(file), ".jsonl"))
	return strings.HasPrefix(name, named) || strings.HasPrefix(strings.ToLower(transcript.OMPSessionOf(file)), named)
}

// shown is the session file and folder omp noted for the terminal of p, started
// by line, in home/terminal-sessions: one file a terminal, "{folder}\n{session file}\n...".
func (o OMP) shown(p Running, line commandLine, home string) (file, dir string, err error) {
	tty, err := terminalOf(p.PID)
	if err != nil {
		return "", "", err
	}
	if tty == "" {
		return "", "", fmt.Errorf("%w: it runs in no terminal", ErrNoSession)
	}
	note := filepath.Join(home, "terminal-sessions", strings.ReplaceAll(tty, "/", "-"))
	raw, err := os.ReadFile(note)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", fmt.Errorf("%w: omp noted none for its terminal %s", ErrNoSession, tty)
	}
	if err != nil {
		return "", "", fmt.Errorf("read omp's note of terminal %s: %w", tty, err)
	}
	info, err := os.Stat(note)
	if err != nil {
		return "", "", fmt.Errorf("read omp's note of terminal %s: %w", tty, err)
	}
	began, err := proc.StartedAt(p.Start)
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) < 2 || lines[1] == "" {
		return "", "", fmt.Errorf("%w: omp's note of terminal %s names no session file", ErrNoSession, tty)
	}
	// The same session opened again leaves the note as it was: an old one is right once an omp told to open it is up.
	if info.ModTime().Before(began.Add(-startSlack)) {
		if time.Since(began) < ompSettle {
			return "", "", fmt.Errorf("%w: it is starting", ErrNoSession)
		}
		if !ompNames(line, lines[1]) {
			return "", "", fmt.Errorf("%w: omp's note of terminal %s is of an omp before it", ErrNoSession, tty)
		}
	}
	err = alone(p.PID, tty, o.Candidate, func(q Running) (bool, error) { // a suspended one, say
		other, err := terminalOf(q.PID)
		return other == tty, err
	})
	return lines[1], lines[0], err
}

// terminalOf is how the terminal of a process is read; a test replaces it.
var terminalOf = proc.TTY

// withoutOwnExtension is args without the extension every launch names anew.
func withoutOwnExtension(args []string) []string {
	path, err := ompExtensionPath()
	if err != nil {
		return args
	}
	var out []string
	for i := 0; i < len(args); i++ {
		if (args[i] == "-e" || args[i] == "--extension") && i+1 < len(args) && args[i+1] == path {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}
