package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/worker"
)

// Seams of the terminal and the worker door; tests replace them with fakes.
var (
	terminalPick = terminal.Pick
	terminalHere = func(ctx context.Context) (terminal.Ref, error) { return terminal.Here(ctx, os.Getenv) }
	startWorker  = worker.Start
)

// launchData is the structured result of new, open, switch and branch.
type launchData struct {
	Address   string   `json:"address"`
	ChatID    string   `json:"chat_id"`
	Hosting   string   `json:"hosting"`
	Terminal  string   `json:"terminal,omitempty"`
	Attach    []string `json:"attach,omitempty"` // the command the caller's terminal execs to show the chat
	Run       []string `json:"run,omitempty"`    // the command to run in the caller's own terminal
	Dir       string   `json:"dir,omitempty"`
	Env       []string `json:"env,omitempty"`
	*turnData          // new with wait: how the first turn ended
}

// runs makes cmd what the caller's own terminal runs.
func (d *launchData) runs(cmd terminal.Command) {
	d.Run, d.Dir = cmd.Argv, cmd.Dir
	for _, k := range slices.Sorted(maps.Keys(cmd.Env)) {
		d.Env = append(d.Env, k+"="+cmd.Env[k])
	}
}

// launcherOf is the engine of c and its Launcher.
func launcherOf(engineName string) (engine.Engine, engine.Launcher, error) {
	eng, err := engine.For(engineName)
	if err != nil {
		return nil, nil, err
	}
	l, ok := eng.(engine.Launcher)
	if !ok {
		return nil, nil, &engine.ErrNoRoute{Engine: engineName, What: "start or resume chats", Why: "its launcher is not built"}
	}
	return eng, l, nil
}

// checkArguments refuses a start eng would refuse for its arguments, before anything is recorded of it.
func checkArguments(eng engine.Engine, s launch.Spec) error {
	if c, ok := eng.(engine.ArgumentChecker); ok {
		return c.CheckArguments(s.EngineArgs())
	}
	return nil
}

// withHome stores home in s's environment under eng's home variable; with
// no home given, the launching process's own value is pinned, so every later
// turn runs in the home the chat was born in, whichever process (another
// engine's waker, a schedule runner) starts it.
func withHome(eng engine.Engine, s launch.Spec, home string) (launch.Spec, error) {
	hv, ok := eng.(engine.HomeVar)
	if home == "" && ok {
		if s.Env[hv.HomeVar()] != "" {
			return s, nil // the caller's own env already names it
		}
		home = os.Getenv(hv.HomeVar())
	}
	if home == "" {
		return s, nil
	}
	if !ok {
		return s, &engine.ErrNoRoute{Engine: eng.Name(), What: "take a home", Why: "it names no home variable"}
	}
	s.Env = maps.Clone(s.Env)
	if s.Env == nil {
		s.Env = map[string]string{}
	}
	s.Env[hv.HomeVar()] = home
	return s, nil
}

// prepare finishes an engine command for c: its folder, the launch
// environment, CROSSCHAT_CHAT, which binds the process's first session to
// c (rule 8), and CROSSCHAT_ENV, the names of the variables of the launch
// environment: a program that starts the engine (settings' bin) tells by it
// what this chat was given from what its terminal merely inherited.
func prepare(cmd terminal.Command, c registry.Chat, s launch.Spec) terminal.Command {
	if cmd.Dir == "" {
		cmd.Dir = s.Dir
	}
	if cmd.Dir == "" {
		cmd.Dir = c.Directory
	}
	env := maps.Clone(s.Env)
	if env == nil {
		env = map[string]string{}
	}
	given := slices.Sorted(maps.Keys(env))
	maps.Copy(env, cmd.Env)
	env["CROSSCHAT_CHAT"] = c.ChatID
	env["CROSSCHAT_ENV"] = strings.Join(given, ",")
	// The caller detection reads these first: one inherited from the chat
	// that launched this one would name that chat as the caller.
	for _, k := range callerEnv {
		if _, set := env[k]; !set {
			env[k] = ""
		}
	}
	cmd.Env = env
	return cmd
}

// callerEnv names the variables an engine sets in its shells to say which
// chat a command runs in.
var callerEnv = []string{"CROSSCHAT_SESSION", "CODEX_THREAD_ID", "PI_SESSION_ID", "PI_SESSION_FILE"}

// spawn runs cmd for c in a new window of backend and stores the pane; a
// spawn that fails ends a chat that never ran.
func spawn(ctx context.Context, reg *registry.Registry, backend terminal.Backend, c registry.Chat, cmd terminal.Command) (registry.Chat, error) {
	ref, err := backend.Spawn(ctx, cmd, c.DisplayName(), c.Space)
	if err != nil {
		if c.Pending() {
			// the caller's cancel may be what failed the spawn: the chat ends all the same
			_, endErr := reg.Record(context.WithoutCancel(ctx), registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: "failed"})
			err = errors.Join(err, endErr)
		}
		return c, fmt.Errorf("start chat %s in %s: %w", c.ChatID, backend.Name(), err)
	}
	pane, t := registry.HostingPane, string(ref)
	return reg.Set(context.WithoutCancel(ctx), c.ChatID, registry.Patch{Hosting: &pane, Terminal: &t, HostGone: c.HostPID})
}

// begun is c once it runs: a chat an open launched counts as ended until its
// session reports, so a verb right behind that open gives it deliveryWait while
// its new terminal is up. Any other chat is returned as it is.
func begun(ctx context.Context, reg *registry.Registry, c registry.Chat) (registry.Chat, error) {
	// spawn alone leaves an ended chat with a terminal and no process.
	if c.Running() || c.Hosting != registry.HostingPane || c.HostPID != 0 || c.Terminal == "" {
		return c, nil
	}
	b, ref, err := paneOf(c)
	if err != nil {
		return c, nil // a terminal nothing drives any more holds no start
	}
	return waitIdle(ctx, reg, c.ChatID, deliveryPoll, deliveryWait, func(now registry.Chat) bool {
		if now.Running() {
			return true
		}
		up, err := b.Alive(ctx, ref)
		return err == nil && !up
	})
}

// postTo stores one message to c from caller and starts c's turn runner
// when c is headless: the step every message insert takes.
func postTo(ctx context.Context, reg *registry.Registry, c registry.Chat, caller *registry.Chat, m registry.Mail) (int64, error) {
	label, err := fromLabel(ctx, reg, caller)
	if err != nil {
		return 0, err
	}
	m.To, m.From = c, caller
	if m.FromLabel == "" {
		m.FromLabel = label
	}
	id, err := reg.Post(ctx, m)
	if err != nil {
		return 0, err
	}
	return id, worker.StartTurns(ctx, reg, c.ChatID)
}

// chatOrCaller is the chat named by text, else the caller.
func chatOrCaller(ctx context.Context, reg *registry.Registry, tool, text string, caller *registry.Chat) (registry.Chat, error) {
	if text != "" {
		return address.Resolve(ctx, reg, text)
	}
	if caller == nil {
		return registry.Chat{}, fmt.Errorf("%s: the caller is not a chat; name one with chat", tool)
	}
	return *caller, nil
}

// launchOf is how c was started. A chat its hooks reported has told no command
// line yet: a scan reads it off the running process, so its flags are not lost.
func launchOf(ctx context.Context, reg *registry.Registry, c registry.Chat) (launch.Spec, error) {
	if c.Launch == "" && c.Running() {
		if _, err := adopt.Scan(ctx, reg); err != nil {
			jsonlog.Error("tools", "a chat's start flags may be lost: not every running engine process could be read", "chat", c.ChatID, "error", err.Error())
		}
		var err error
		if c, err = reg.Get(ctx, c.ChatID); err != nil {
			return launch.Spec{}, err
		}
	}
	return launch.Decode(c.Launch)
}

// runnerLive reports whether c has a headless turn in flight.
func runnerLive(c registry.Chat) bool {
	return c.RunnerPID != 0 && proc.Alive(c.RunnerPID, c.RunnerStart)
}

// showHere brings the pane in front of the terminal this process runs in.
func showHere(ctx context.Context, backend terminal.Backend, ref terminal.Ref) ([]string, error) {
	caller, err := terminalHere(ctx)
	if err != nil {
		return nil, err
	}
	return backend.Show(ctx, ref, caller)
}

// paneOf is the terminal backend of a pane chat, which proves the chat's
// process before each act; ErrNoTerminal when crosschat drives none for it.
func paneOf(c registry.Chat) (terminal.Backend, terminal.Ref, error) {
	if c.Hosting == registry.HostingHeadless {
		return nil, "", fmt.Errorf("chat %s is headless: %w", c.ChatID, terminal.ErrNoTerminal)
	}
	ref := terminal.Ref(c.Terminal)
	if ref == "" {
		return nil, "", fmt.Errorf("chat %s runs in a terminal crosschat does not know: %w", c.ChatID, terminal.ErrNoTerminal)
	}
	b, err := registry.TerminalFor(ref, proc.Process{PID: c.HostPID, Start: c.HostStart})
	if err != nil {
		return nil, "", fmt.Errorf("chat %s: %w", c.ChatID, err)
	}
	return b, ref, nil
}

func launchResult(ctx context.Context, reg *registry.Registry, c registry.Chat, verb string, d launchData) (Result, error) {
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	d.Address, d.ChatID, d.Hosting, d.Terminal = addr, c.ChatID, c.Hosting, c.Terminal
	where := "headless"
	if c.Hosting == registry.HostingPane {
		where = "in " + dash(c.Terminal)
	}
	return Result{Text: fmt.Sprintf("%s %q (%s) %s", verb, addr, c.ChatID, where), Data: d}, nil
}

type newArgs struct {
	Engine    string            `json:"engine"`
	Name      string            `json:"name"`
	Directory string            `json:"directory"`
	Model     string            `json:"model"`
	Effort    string            `json:"effort"`
	Home      string            `json:"home"`
	Terminal  string            `json:"terminal"`
	Space     string            `json:"space"`
	Prompt    string            `json:"prompt"`
	Env       map[string]string `json:"env"`
	Bin       string            `json:"bin"`
	Args      []string          `json:"args"`
	First     []string          `json:"first"` // engine arguments of this first start alone (launch.Spec.First)
	Here      bool              `json:"here"`  // the caller runs the chat in its own terminal
	Attach    bool              `json:"attach"`
	Wait      *int              `json:"wait"` // seconds to wait for the answer to prompt, 0 no limit; absent: no wait
	Settle    *int              `json:"settle"`
}

// newChat is `new`: mint the chat (rule 8), store its launch, then start it
// in a terminal, or as a headless chat whose first message is the prompt.
func newChat(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a newArgs
	if err := decode("new", args, &a); err != nil {
		return Result{}, err
	}
	if a.Engine == "" {
		a.Engine = "claude"
	}
	if a.Terminal == "" {
		a.Terminal = "auto"
	}
	if a.Wait == nil && a.Settle != nil || a.Wait != nil && a.Prompt == "" {
		return Result{}, errors.New("new: wait needs a prompt to wait for, and settle needs wait")
	}
	if a.Here && (a.Terminal != "auto" || a.Attach || a.Wait != nil) {
		return Result{}, errors.New("new: --here runs the chat in this terminal: give no --terminal, --attach or --wait beside it")
	}
	deadline, settle, err := waitFlags("new", a.Wait, a.Settle, 0)
	if err != nil {
		return Result{}, err
	}
	eng, launcher, err := launcherOf(a.Engine)
	if err != nil {
		return Result{}, err
	}
	if a.Directory == "" {
		if a.Directory, err = os.Getwd(); err != nil {
			return Result{}, fmt.Errorf("new: the folder: %w", err)
		}
	}
	set, _ := settingsOf(a.Engine) // homeNamed refuses a name a broken file leaves unknown
	if a.Home, err = homeNamed(a.Engine, a.Home); err != nil {
		return Result{}, fmt.Errorf("new: %w", err)
	}
	if a.Home == "" {
		a.Home = birthHome(ctx, reg, eng, set, a.Env)
	}
	spec, err := withHome(eng, launch.Spec{Bin: cmp.Or(a.Bin, set.Bin), Args: a.Args, Env: a.Env, Dir: a.Directory, First: a.First}, a.Home)
	if err != nil {
		return Result{}, err
	}
	if err := checkArguments(eng, spec); err != nil {
		return Result{}, err
	}
	var backend terminal.Backend
	if !a.Here {
		if backend, err = terminalPick(a.Terminal); err != nil {
			return Result{}, err
		}
	}
	hosting, here := registry.HostingHeadless, terminal.Ref("")
	if backend != nil || a.Here {
		hosting = registry.HostingPane
	}
	if a.Here {
		if here, err = terminalHere(ctx); err != nil {
			// The chat starts all the same: its first hook names the terminal.
			jsonlog.Error("new", "terminal unknown", "engine", a.Engine, "error", err.Error())
		}
	}
	if hosting == registry.HostingHeadless && len(a.First) > 0 {
		return Result{}, errors.New("new: arguments of the first start alone need a terminal: a headless chat starts anew at each turn")
	}
	c, err := reg.Mint(ctx, registry.Chat{Engine: a.Engine, Name: a.Name, Directory: a.Directory, Model: a.Model, Effort: a.Effort, Home: a.Home, Hosting: hosting, Terminal: string(here), Launch: spec.Encode(), Space: a.Space})
	if err != nil {
		return Result{}, err
	}
	var d launchData
	// A chat this new has said nothing: whatever it answers is the answer.
	started := func(own int64) (Result, error) {
		res, err := launchResult(ctx, reg, c, "started", d)
		if err != nil || a.Wait == nil {
			return res, err
		}
		return firstAnswer(ctx, reg, c, own, settle, deadline, res)
	}
	if hosting == registry.HostingHeadless {
		var own int64
		if a.Prompt != "" {
			if own, err = postTo(ctx, reg, c, caller, registry.Mail{Body: a.Prompt}); err != nil {
				return Result{}, err
			}
		}
		return started(own)
	}
	cmd, err := launcher.Interactive(c, spec, a.Prompt)
	if err != nil {
		return Result{}, err
	}
	cmd = prepare(cmd, c, spec)
	if a.Here {
		d.runs(cmd)
		return started(0)
	}
	if c, err = spawn(ctx, reg, backend, c, cmd); err != nil {
		return Result{}, err
	}
	if a.Attach {
		if d.Attach, err = showHere(ctx, backend, terminal.Ref(c.Terminal)); err != nil {
			return Result{}, err
		}
	}
	return started(0)
}

// firstAnswer waits for the first turn of the chat res says was started: its
// answer is the text, a failure keeps the address to go on with.
func firstAnswer(ctx context.Context, reg *registry.Registry, c registry.Chat, own int64, settle time.Duration, deadline time.Time, res Result) (Result, error) {
	d := res.Data.(launchData)
	d.turnData = &turnData{}
	log := startLog(ctx, c)
	log.follow(c, "", false) // a new chat: its first prompt is the one waited for
	err := awaitTurn(ctx, reg, c.ChatID, 0, own, settle, deadline, log, d.turnData)
	if err == nil {
		return Result{Text: d.Answer, Data: d}, nil
	}
	if c, gerr := reg.Get(ctx, c.ChatID); gerr == nil && c.Pending() && errors.Is(err, ErrAskTimeout) {
		d.Outcome = "undelivered"
		err = fmt.Errorf("%w: its process has begun no session yet; its screen may ask something", ErrAskUndelivered)
		if text, held, lerr := dialogOf(ctx, c); lerr != nil {
			err = fmt.Errorf("%w (its screen could not be read: %v)", err, lerr)
		} else if held {
			d.Error = text
			err = fmt.Errorf("%w: its process has begun no session yet; a dialog holds it: %s", ErrAskUndelivered, text)
		}
	}
	return Result{Data: d}, &PartialError{Text: res.Text, Err: fmt.Errorf("new: %q: %w", d.Address, err)}
}

// dialogOf is the question c's screen holds it at, when its engine reads one.
func dialogOf(ctx context.Context, c registry.Chat) (string, bool, error) {
	if c.Hosting != registry.HostingPane {
		return "", false, nil
	}
	eng, err := engine.For(c.Engine)
	if err != nil {
		return "", false, err
	}
	holder, ok := eng.(engine.Holder)
	if !ok {
		return "", false, nil
	}
	b, ref, err := paneOf(c)
	if err != nil {
		return "", false, err
	}
	screen, err := b.Capture(ctx, ref, dialogTail)
	if err != nil {
		return "", false, err
	}
	text, held := holder.Dialog(screen)
	return text, held, nil
}

// dialogTail is how many lines of the screen a dialog is read from.
const dialogTail = 60

type openArgs struct {
	Chat string `json:"chat"`
	Here bool   `json:"here"` // the caller's own terminal can run the chat when no backend can
	// InPlace resumes a chat in the caller's terminal though a backend could give it a window.
	InPlace bool `json:"in_place"`
	// Terminal is the backend a resumed chat gets its window in, "" = auto; a running chat's window stays where it is.
	Terminal string `json:"terminal"`
	// Detached shows the chat to nobody: the result says how to see it, and no terminal moves to it.
	Detached bool `json:"detached"`
}

// named is the backend a.Terminal names, nil for auto. A named terminal that
// cannot run is refused before anything else, as new refuses it.
func (a openArgs) named(tool string) (terminal.Backend, error) {
	switch a.Terminal {
	case "", "auto":
		return nil, nil
	case "tmux", "herdr":
	default:
		return nil, fmt.Errorf("%s: terminal %q: want auto, tmux or herdr", tool, a.Terminal)
	}
	if a.InPlace {
		return nil, fmt.Errorf("%s: --here runs the chat in this terminal: give --here or --terminal, not both", tool)
	}
	return terminalPick(a.Terminal)
}

// show brings the pane in front of the caller, or, detached, only answers
// what a terminal runs to see it.
func (a openArgs) show(ctx context.Context, b terminal.Backend, ref terminal.Ref) ([]string, error) {
	if a.Detached {
		return b.Show(ctx, ref, "")
	}
	return showHere(ctx, b, ref)
}

// openChat is `open`: show a running pane chat; resume a headless or ended
// one in a new window (or, with no backend, in the caller's terminal).
func openChat(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a openArgs
	if err := decode("open", args, &a); err != nil {
		return Result{}, err
	}
	backend, err := a.named("open")
	if err != nil {
		return Result{}, err
	}
	c, err := address.Resolve(ctx, reg, a.Chat)
	if err != nil {
		return Result{}, err
	}
	return open(ctx, reg, c, a, backend, "opened")
}

// open shows or resumes c; backend is the one a names, nil for auto.
func open(ctx context.Context, reg *registry.Registry, c registry.Chat, a openArgs, backend terminal.Backend, verb string) (Result, error) {
	var d launchData
	c, err := begun(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	if c.Running() && c.Hosting == registry.HostingPane {
		backend, ref, err := paneOf(c)
		if err != nil {
			return Result{}, err
		}
		if d.Attach, err = a.show(ctx, backend, ref); err != nil {
			return Result{}, err
		}
		return launchResult(ctx, reg, c, verb, d)
	}
	if c.Running() && runnerLive(c) {
		return Result{}, fmt.Errorf("open: chat %s is running a headless turn; open it when the turn ends", c.ChatID)
	}
	_, launcher, err := launcherOf(c.Engine)
	if err != nil {
		return Result{}, err
	}
	spec, err := launchOf(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	cmd, err := launcher.Interactive(c, spec, "")
	if err != nil {
		return Result{}, err
	}
	cmd = prepare(cmd, c, spec)
	if backend == nil && !a.InPlace {
		if backend, err = terminalPick("auto"); err != nil {
			return Result{}, err
		}
	}
	if backend == nil {
		if !a.Here && !a.InPlace {
			return Result{}, fmt.Errorf("open: no terminal backend to resume chat %s in: %w", c.ChatID, terminal.ErrNoTerminal)
		}
		d.runs(cmd)
		return launchResult(ctx, reg, c, verb, d)
	}
	if c, err = spawn(ctx, reg, backend, c, cmd); err != nil {
		return Result{}, err
	}
	if d.Attach, err = a.show(ctx, backend, terminal.Ref(c.Terminal)); err != nil {
		return Result{}, err
	}
	return launchResult(ctx, reg, c, verb, d)
}

// switchChat is `switch`: the engine's Selector for a running chat, else open.
func switchChat(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a openArgs
	if err := decode("switch", args, &a); err != nil {
		return Result{}, err
	}
	backend, err := a.named("switch")
	if err != nil {
		return Result{}, err
	}
	c, err := address.Resolve(ctx, reg, a.Chat)
	if err != nil {
		return Result{}, err
	}
	eng, err := engine.For(c.Engine)
	if err != nil {
		return Result{}, err
	}
	if s, ok := eng.(engine.Selector); ok && c.Running() {
		err := s.Select(ctx, c)
		var noRoute *engine.ErrNoRoute
		if err == nil {
			return launchResult(ctx, reg, c, "switched to", launchData{})
		}
		if !errors.As(err, &noRoute) {
			return Result{}, err
		}
	}
	return open(ctx, reg, c, a, backend, "opened")
}

type branchArgs struct {
	Chat      string `json:"chat"`
	Name      string `json:"name"`
	Directory string `json:"directory"`
	Terminal  string `json:"terminal"`
	Space     string `json:"space"`
	Home      string `json:"home"`
	Prompt    string `json:"prompt"`
	// Bin and Args replace what the fork inherits from its source's launch spec; Env overlays it key by key.
	Bin  string            `json:"bin"`
	Env  map[string]string `json:"env"`
	Args []string          `json:"args"`
}

// branch is `branch`: a new chat whose first session is a fork of the
// source chat's conversation.
func branch(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a branchArgs
	if err := decode("branch", args, &a); err != nil {
		return Result{}, err
	}
	from, err := chatOrCaller(ctx, reg, "branch", a.Chat, caller)
	if err != nil {
		return Result{}, err
	}
	if a.Terminal == "" {
		a.Terminal = "auto"
	}
	eng, launcher, err := launcherOf(from.Engine)
	if err != nil {
		return Result{}, err
	}
	spec, err := launchOf(ctx, reg, from)
	if err != nil {
		return Result{}, err
	}
	if a.Directory != "" {
		spec.Dir = a.Directory
	}
	if spec.Dir == "" {
		spec.Dir = from.Directory
	}
	spec = overlay(spec, a.Bin, a.Env, a.Args)
	if err := checkArguments(eng, spec); err != nil {
		return Result{}, err
	}
	if a.Home, err = homeNamed(from.Engine, a.Home); err != nil {
		return Result{}, fmt.Errorf("branch: %w", err)
	}
	home := from.Home
	if hv, ok := eng.(engine.HomeVar); ok && a.Env[hv.HomeVar()] != "" {
		home = a.Env[hv.HomeVar()]
	}
	if a.Home != "" {
		home = a.Home
		if spec, err = withHome(eng, spec, a.Home); err != nil {
			return Result{}, err
		}
	}
	backend, err := terminalPick(a.Terminal)
	if err != nil {
		return Result{}, err
	}
	hosting := registry.HostingHeadless
	if backend != nil {
		hosting = registry.HostingPane
	}
	c, err := reg.Mint(ctx, registry.Chat{Engine: from.Engine, Name: a.Name, Directory: spec.Dir, Model: from.Model, Effort: from.Effort, Home: home, Hosting: hosting, Launch: spec.Encode(), ParentChat: from.ChatID, Space: a.Space})
	if err != nil {
		return Result{}, err
	}
	if backend == nil {
		if a.Prompt != "" {
			if _, err := postTo(ctx, reg, c, caller, registry.Mail{Body: a.Prompt}); err != nil {
				return Result{}, err
			}
		}
		return launchResult(ctx, reg, c, "branched", launchData{})
	}
	cmd, err := launcher.Fork(from, c, spec, false, a.Prompt)
	if err != nil {
		return Result{}, err
	}
	if c, err = spawn(ctx, reg, backend, c, prepare(cmd, c, spec)); err != nil {
		return Result{}, err
	}
	return launchResult(ctx, reg, c, "branched", launchData{})
}

// overlay is s under what a caller gave: bin and args replace, env overlays key by key.
func overlay(s launch.Spec, bin string, env map[string]string, args []string) launch.Spec {
	if bin != "" {
		s.Bin = bin
	}
	if args != nil {
		s.Args = args
	}
	if env != nil {
		s.Env = maps.Clone(s.Env)
		if s.Env == nil {
			s.Env = map[string]string{}
		}
		maps.Copy(s.Env, env)
	}
	return s
}

type reloadArgs struct {
	Chat   string            `json:"chat"`
	Model  string            `json:"model"`
	Effort string            `json:"effort"`
	Home   string            `json:"home"`
	Bin    string            `json:"bin"` // the engine binary from now on
	Env    map[string]string `json:"env"`
	Args   []string          `json:"args"`
	// Directory is the folder the chat is next started in.
	Directory string   `json:"directory"`
	New       bool     `json:"new"`
	Hide      bool     `json:"hide"` // with new: the chat left behind is hidden as kill hides one
	Then      []string `json:"then"` // each sent once the turn before it ended
	Force     bool     `json:"force"`
	// Typed is a reload the person typed in the chat itself: a draft its input shows now was parked and brought back.
	Typed bool `json:"typed"`
}

// reload is `reload`: retune in place where the engine can; a headless chat
// takes the new spec at its next turn; a pane chat is restarted in its pane
// by the reload worker.
func reload(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a reloadArgs
	if err := decode("reload", args, &a); err != nil {
		return Result{}, err
	}
	if a.Hide && !a.New {
		return Result{}, errors.New("reload: hide needs new: it hides the chat left behind")
	}
	if slices.Contains(a.Then, "") {
		return Result{}, errors.New("reload: a then message is empty")
	}
	if a.Directory != "" {
		dir, err := filepath.Abs(a.Directory)
		if err != nil {
			return Result{}, fmt.Errorf("reload: directory: %w", err)
		}
		if info, err := os.Stat(dir); err != nil {
			return Result{}, fmt.Errorf("reload: directory: %w", err)
		} else if !info.IsDir() {
			return Result{}, fmt.Errorf("reload: directory %s is not a folder", dir)
		}
		a.Directory = dir
	}
	c, err := chatOrCaller(ctx, reg, "reload", a.Chat, caller)
	if err != nil {
		return Result{}, err
	}
	if c, err = begun(ctx, reg, c); err != nil {
		return Result{}, err
	}
	var half registry.ReloadOrder // an earlier --new of this chat that failed halfway
	if a.New {
		if c, half, err = halfReplaced(ctx, reg, c); err != nil {
			return Result{}, fmt.Errorf("reload: %w", err)
		}
	}
	eng, _, err := launcherOf(c.Engine)
	if err != nil {
		return Result{}, err
	}
	if a.Home, err = homeNamed(c.Engine, a.Home); err != nil {
		return Result{}, fmt.Errorf("reload: %w", err)
	}
	tuneOnly := (a.Model != "" || a.Effort != "") && a.Home == "" && a.Bin == "" && a.Env == nil && a.Args == nil && a.Directory == "" && !a.New
	// A restart already waiting would undo a retune, so the newest order restarts.
	old, pending, err := liveReload(ctx, reg, c.ChatID)
	if err != nil {
		return Result{}, fmt.Errorf("reload: %w", err)
	}
	if r, ok := eng.(engine.Retuner); ok && tuneOnly && !pending && c.Running() && c.Hosting == registry.HostingPane {
		err := r.Retune(ctx, c, a.Model, a.Effort)
		var noRoute *engine.ErrNoRoute
		if err == nil {
			if c, err = reg.Set(ctx, c.ChatID, registry.Patch{Model: nonEmpty(a.Model), Effort: nonEmpty(a.Effort)}); err != nil {
				return Result{}, err
			}
			if err := postChain(ctx, reg, c, caller, "", 0, a.Then); err != nil {
				return Result{}, fmt.Errorf("reload: chat %s was retuned, but %w", c.ChatID, err)
			}
			return launchResult(ctx, reg, c, "retuned", launchData{})
		}
		if !errors.As(err, &noRoute) {
			return Result{}, err
		}
	}
	// The newest order wins field by field; what it does not name is kept from the one still waiting.
	if pending {
		a.Home, a.Directory = cmp.Or(a.Home, old.Home), cmp.Or(a.Directory, old.Directory)
		a.Model, a.Effort = cmp.Or(a.Model, old.Model), cmp.Or(a.Effort, old.Effort)
		if len(a.Then) == 0 && !old.Taken { // a taken order's messages are on their way
			a.Then = old.Then
		}
	}
	var spec launch.Spec
	if pending && old.Launch != "" {
		spec, err = launch.Decode(old.Launch)
	} else {
		spec, err = launchOf(ctx, reg, c)
	}
	if err != nil {
		return Result{}, err
	}
	spec = overlay(spec, a.Bin, a.Env, a.Args)
	if err := checkArguments(eng, spec); err != nil {
		return Result{}, err
	}
	if spec, err = withHome(eng, spec, a.Home); err != nil {
		return Result{}, err
	}
	if a.Directory != "" {
		spec.Dir = a.Directory
	}
	raw := spec.Encode()
	p := registry.Patch{Launch: &raw, Model: nonEmpty(a.Model), Effort: nonEmpty(a.Effort)}
	if !a.New { // --new gives the folder to the successor; the chat it replaces keeps its own
		p.Directory, p.Home = nonEmpty(a.Directory), nonEmpty(a.Home)
	}
	// A running pane chat is restarted by the worker, and its row keeps naming the running process until then.
	deferred := c.Hosting == registry.HostingPane && c.Running()
	if deferred {
		b, ref, err := paneOf(c)
		if err != nil {
			return Result{}, err
		}
		if !a.Force && !a.Typed {
			if err := inputClear(ctx, eng, b, ref, c.ChatID); err != nil {
				return Result{}, err
			}
		}
	}
	if !deferred {
		if c, err = reg.Set(ctx, c.ChatID, p); err != nil {
			return Result{}, err
		}
	}
	target := c
	if a.New {
		home := c.Home
		if a.Home != "" {
			home = a.Home
		}
		if half.New != "" {
			target, err = reg.Set(ctx, half.New, registry.Patch{Launch: &raw, Model: nonEmpty(a.Model), Effort: nonEmpty(a.Effort), Directory: nonEmpty(a.Directory), Home: nonEmpty(a.Home)})
		} else {
			target, err = reg.Mint(ctx, registry.Chat{Engine: c.Engine, Directory: cmp.Or(a.Directory, c.Directory), Model: cmp.Or(a.Model, c.Model), Effort: cmp.Or(a.Effort, c.Effort), Home: home, Hosting: c.Hosting, Terminal: c.Terminal, Launch: raw, Space: c.Space})
		}
		if err != nil {
			return Result{}, err
		}
	}
	if !deferred && a.New {
		return replaceNow(ctx, reg, c, target, caller, half, a.Hide, a.Then)
	}
	if !deferred {
		// What is done here replaces a restart still waiting.
		waited, ok, err := reg.ClaimReload(ctx, c.ChatID, 0)
		if err != nil {
			return Result{}, err
		}
		left := ""
		if ok && waited.New != "" && !waited.Taken {
			left = dropReplaced(ctx, reg, waited.New)
		}
		if err := postChain(ctx, reg, target, caller, "", 0, a.Then); err != nil {
			return Result{}, err
		}
		res, err := launchResult(ctx, reg, target, "reloaded", launchData{})
		if err == nil {
			res.Text += left
		}
		return res, err
	}
	order := registry.ReloadOrder{Launch: raw, Model: a.Model, Effort: a.Effort, Directory: a.Directory, Home: a.Home,
		Force: a.Force, Hide: a.Hide, Then: a.Then, At: time.Now().UnixMilli()}
	if a.New {
		order.New = target.ChatID
	}
	var previous *registry.ReloadOrder
	// A worker may have restarted the chat since it was read: what was built from that reading is then stale.
	if c.HostPID != 0 {
		var now registry.Chat
		if now, err = reg.Get(ctx, c.ChatID); err == nil && now.HostPID != c.HostPID {
			err = fmt.Errorf("reload: chat %s was restarted meanwhile, run reload again", c.ChatID)
		}
	}
	if err == nil {
		previous, err = reg.SetReload(ctx, c.ChatID, order)
	}
	if err == nil {
		err = startWorker(ctx, "reload", "--chat", c.ChatID, "--ordered")
		if err != nil { // no restart happens for this order: what waited before it waits on
			held, restoreErr := reg.RestoreReload(context.WithoutCancel(ctx), c.ChatID, order.At, previous)
			if restoreErr == nil && !held { // an earlier order's worker took this one: it is restarting
				jsonlog.Error("reload", "no worker started; a waiting one took the order", "chat", c.ChatID, "error", err.Error())
				err = nil
			} else {
				err = errors.Join(err, restoreErr)
			}
		}
	}
	if err != nil {
		if a.New {
			err = errors.Join(err, dropTarget(context.WithoutCancel(ctx), reg, target.ChatID))
		}
		return Result{}, err
	}
	left := ""
	if previous != nil && previous.New != "" && !previous.Taken {
		left = dropReplaced(ctx, reg, previous.New)
	}
	res, err := launchResult(ctx, reg, target, "reloading", launchData{})
	if err == nil {
		if !a.Force {
			res.Text += " once its turn ends"
		}
		res.Text += left
	} else if a.New { // the restart comes all the same
		err = fmt.Errorf("reload: chat %s is being reloaded as %s, but %w", c.ChatID, target.ChatID, err)
	}
	return res, err
}

// halfReplaced finds the reload --new that failed after it made the chat to
// take c's place: the chat it replaces, c itself or, when c is the one made, the
// chat before it. A made chat that ended or got a prompt of another's went its
// own way: c is then reloaded as any chat is.
func halfReplaced(ctx context.Context, reg *registry.Registry, c registry.Chat) (registry.Chat, registry.ReloadOrder, error) {
	oldID, half, err := reg.HalfReload(ctx, c.ChatID)
	if err != nil || oldID == "" {
		return c, registry.ReloadOrder{}, err
	}
	made, err := reg.Get(ctx, half.New)
	if err != nil {
		return c, registry.ReloadOrder{}, err
	}
	if !made.Running() || made.PromptCount > len(half.Then) {
		return c, registry.ReloadOrder{}, nil
	}
	old := c
	if oldID != c.ChatID {
		if old, err = reg.Get(ctx, oldID); err != nil {
			return c, registry.ReloadOrder{}, err
		}
	}
	// One opened in a pane again went its own way too.
	if old.Hosting == registry.HostingPane && old.Running() {
		return c, registry.ReloadOrder{}, nil
	}
	return old, half, nil
}

// replaceNow gives the place of c, which no process in a pane holds, to target
// at once. Until all of it is done the chat's order says how far it came, so
// that the same reload again finishes with target instead of making another.
func replaceNow(ctx context.Context, reg *registry.Registry, c, target registry.Chat, caller *registry.Chat, half registry.ReloadOrder, hide bool, then []string) (_ Result, err error) {
	began, again := time.Now(), half.New != ""
	defer func() {
		outcome := "done"
		if err != nil {
			outcome = "failed"
		}
		jsonlog.Info("reload", "chat replaced without a restart", "chat", c.ChatID, "successor", target.ChatID, "outcome", outcome,
			"cause", map[bool]string{false: "asked", true: "asked-again"}[again], "thens", len(then), "ms", time.Since(began).Milliseconds())
	}()
	half.New, half.At, half.Half, half.Taken = target.ChatID, began.UnixMilli(), true, true
	waited, err := reg.SetReload(ctx, c.ChatID, half) // replaces a restart still waiting
	if err != nil {
		if !again {
			err = errors.Join(err, dropTarget(context.WithoutCancel(ctx), reg, target.ChatID))
		}
		return Result{}, err
	}
	left := ""
	if waited != nil && waited.New != "" && !waited.Taken {
		left = dropReplaced(ctx, reg, waited.New)
	}
	unmoved, replaceErr := replaced(ctx, reg, c, target.ChatID, hide)
	if unmoved != "" {
		left = "; " + unmoved + left
	}
	// The then messages are queued whatever replacing the old chat said.
	rest := then
	if n := len(half.Then); len(then) >= n && slices.Equal(then[:n], half.Then) {
		rest = then[n:]
	}
	half, postErr := queueThen(ctx, reg, c.ChatID, target, caller, half, rest)
	var res Result
	if err = errors.Join(replaceErr, postErr); err == nil {
		res, err = launchResult(ctx, reg, target, "reloaded", launchData{})
	}
	if err != nil {
		return Result{}, fmt.Errorf("reload: chat %s was reloaded as %s, but %w%s", c.ChatID, target.ChatID, err, left)
	}
	if _, _, err := reg.ClaimReload(context.WithoutCancel(ctx), c.ChatID, half.At); err != nil {
		// Done all the same; what stays is passed over once the new chat is prompted.
		jsonlog.Error("reload", "cannot drop the order of a finished reload", "chat", c.ChatID, "successor", target.ChatID, "error", err.Error())
	}
	res.Text += left
	return res, nil
}

// queueThen queues rest for target, which takes chatID's place, noting in the
// same write how far the reload came, and starts its turn when it holds any of
// the reload's messages, one an earlier run could not start among them.
func queueThen(ctx context.Context, reg *registry.Registry, chatID string, target registry.Chat, caller *registry.Chat, half registry.ReloadOrder, rest []string) (registry.ReloadOrder, error) {
	label, err := fromLabel(ctx, reg, caller)
	if err != nil {
		return half, err
	}
	mails := make([]registry.Mail, len(rest))
	for i, body := range rest {
		mails[i] = registry.Mail{To: target, From: caller, FromLabel: label, Body: body}
	}
	half, err = reg.QueueForReload(context.WithoutCancel(ctx), chatID, half, mails)
	if len(half.Then) > 0 {
		err = errors.Join(err, worker.StartTurns(ctx, reg, target.ChatID))
	}
	return half, err
}

// inputClear refuses a reload that would lose what a person typed: two looks,
// as a suggestion is told from a draft only once it stood still between them.
// A chat that shows no input yet, as one just started, is given deliveryWait to
// draw it.
func inputClear(ctx context.Context, eng engine.Engine, b terminal.Backend, ref terminal.Ref, chatID string) error {
	for deadline := time.Now().Add(deliveryWait); time.Now().Before(deadline); {
		// An unreadable screen is refused below, in words.
		if shown, err := engine.InputShown(ctx, eng, b, ref); shown || err != nil {
			break
		}
		if err := sleep(ctx, deliveryPoll); err != nil {
			return err
		}
	}
	for look := 0; ; look++ {
		free, err := engine.InputFree(ctx, eng, b, ref)
		if err != nil {
			return fmt.Errorf("reload: chat %s: its input could not be read: %w; --force reloads anyway", chatID, err)
		}
		if free {
			return nil
		}
		if look == 1 {
			return fmt.Errorf("reload: chat %s: its input holds a draft (or shows no input); --force reloads anyway", chatID)
		}
		if err := sleep(ctx, deliveryPoll); err != nil {
			return err
		}
	}
}

// leftSuffix marks the name of a chat `reload --new` left behind.
const leftSuffix = " (before --new)"

// keepsName reports whether the chat that takes c's place takes its name too:
// a title an engine made up of what was said belongs to that conversation.
func keepsName(c registry.Chat) bool { return c.Name != "" && c.NameSource == "user" }

// replaced ends c, whose place a reload gave to the chat newID. The name a
// person gave c goes with the place, so it reaches the chat that runs, and c
// is named as the one left behind. Its engine's own title follows; one that
// cannot be set is logged, as the reload itself is done. The schedules still to
// fire for c go to newID too; a move that fails is logged and returned as
// unmoved, a sentence for the caller, never as the reload's failure. Run again
// after a failure it does what is left.
func replaced(ctx context.Context, reg *registry.Registry, c registry.Chat, newID string, hide bool) (unmoved string, _ error) {
	if err := reg.MoveSchedules(ctx, c.ChatID, newID); err != nil {
		unmoved = fmt.Sprintf("the schedules of chat %s did NOT move to chat %s: %v", c.ChatID, newID, err)
		jsonlog.Error("tools", unmoved, "chat", c.ChatID, "successor", newID, "error", err.Error())
	}
	end := registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: "replaced"}
	name := c.Name
	if c.EndReason == "replaced" { // an earlier run marked it already
		name = strings.TrimSuffix(name, leftSuffix)
	}
	named := keepsName(c)
	if named {
		end.Name, end.NameSource = name+leftSuffix, "user"
	}
	c, err := reg.Record(ctx, end)
	if err == nil && hide {
		_, err = reg.Set(ctx, c.ChatID, registry.Patch{KilledAt: &c.EndedAt})
	}
	if err != nil || !named {
		return unmoved, err
	}
	target, err := reg.Get(ctx, newID)
	if err != nil {
		return unmoved, err
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: target.Engine, SessionID: target.SessionID, Name: name, NameSource: "user"}); err != nil {
		return unmoved, err
	}
	if _, err := pushName(ctx, c, c.Name); err != nil {
		jsonlog.Error("tools", "the chat a reload left behind keeps its old title in its engine", "chat", c.ChatID, "name", c.Name, "error", err.Error())
	}
	return unmoved, nil
}

// postChain stores bodies for c, each held until the turn of the one before
// it ended; after is the message the first one follows, 0 none.
func postChain(ctx context.Context, reg *registry.Registry, c registry.Chat, caller *registry.Chat, label string, after int64, bodies []string) error {
	for i, body := range bodies {
		var err error
		if after, err = postTo(ctx, reg, c, caller, registry.Mail{Body: body, FromLabel: label, AfterID: after}); err != nil {
			return fmt.Errorf("then message %d of %d: %w", i+1, len(bodies), err)
		}
	}
	return nil
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// waitIdle polls chatID every poll until it is idle with no turn in flight,
// ended, or limit passes; it returns the chat as last read.
func waitIdle(ctx context.Context, reg *registry.Registry, chatID string, poll, limit time.Duration, until func(registry.Chat) bool) (registry.Chat, error) {
	deadline := time.Now().Add(limit)
	for {
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return c, err
		}
		if until(c) || !time.Now().Before(deadline) {
			return c, nil
		}
		if err := sleep(ctx, poll); err != nil {
			return c, err
		}
	}
}
