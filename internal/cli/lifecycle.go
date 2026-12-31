package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
)

// lifecycleVerbs are the verbs that start, show, drive and stop chats, and
// the workers they start.
func lifecycleVerbs() []verb {
	js := map[string]bool{"json": false}
	return []verb{
		{"new", "[--engine claude|codex|opencode|omp] [--name N] [--directory D] [--model M] [--effort E] [--home H] [--terminal auto|tmux|herdr|none] [--here] [--space S] [--prompt-file F] [--attach] [--wait S [--settle S] [--progress]] [--env K[=V]]... [--bin PATH] [--first ENGINE_ARG]... [--json] [PROMPT] [-- ENGINE_ARGS...]",
			map[string]bool{"here": false, "first": true, "engine": true, "name": true, "directory": true, "model": true, "effort": true, "home": true, "terminal": true, "space": true, "prompt-file": true, "attach": false, "wait": true, "settle": true, "progress": false, "env": true, "bin": true, "json": false}, -1, runNew},
		{"open", "CHAT [--here] [--terminal auto|tmux|herdr] [--detached] [--json]", map[string]bool{"here": false, "detached": false, "terminal": true, "json": false}, 1, runOpen("open")},
		{"switch", "CHAT [--terminal auto|tmux|herdr] [--json]", map[string]bool{"terminal": true, "json": false}, 1, runOpen("switch")},
		{"capture", "CHAT [--tail N] [--json]", map[string]bool{"tail": true, "json": false}, 1, runCapture},
		{"keys", "[--delay MS] [--literal] [--capture] [--json] CHAT KEY...", map[string]bool{"delay": true, "literal": false, "capture": false, "json": false}, -1, runKeys},
		{"kill", "CHAT [--now] [--json]", map[string]bool{"now": false, "json": false}, 1, runKill},
		{"unkill", "CHAT [--json]", js, 1, chatTool("unkill")},
		{"end", "CHAT [--json]", js, 1, chatTool("end")},
		{"exit", "[--json]", js, 0, runExit},
		{"reload", "[--chat CHAT] [--model M] [--effort E] [--home H] [--directory D] [--env K[=V]]... [--bin PATH] [--new [--hide]] [--then PROMPT]... [--force] [--typed] [--json] [-- ENGINE_ARGS...]",
			map[string]bool{"chat": true, "model": true, "effort": true, "home": true, "directory": true, "env": true, "bin": true, "new": false, "hide": false, "then": true, "force": false, "typed": false, "json": false}, -1, runReload},
		{"branch", "[--chat CHAT] [--name N] [--directory D] [--terminal auto|tmux|herdr|none] [--space S] [--home H] [--bin PATH] [--env K[=V]]... [--json] [PROMPT] [-- ENGINE_ARGS...]",
			map[string]bool{"chat": true, "name": true, "directory": true, "terminal": true, "space": true, "home": true, "bin": true, "env": true, "json": false}, -1, runBranch},
		{"join", "CHAT|--all [--json]", map[string]bool{"all": false, "json": false}, -1, runJoin},
		{"space", "[NAME] [--chat CHAT] [--json]", map[string]bool{"chat": true, "json": false}, -1, runSpace},
		{"resolve", "ADDRESS [--json]", js, 1, chatTool("resolve")},
		{"omp-extension", "", map[string]bool{}, 0, func(_ context.Context, e env, _ command) int {
			path, err := engine.OMPExtension()
			if err != nil {
				return fail(e, err)
			}
			fmt.Fprintln(e.stdout, path)
			return exitDone
		}},
		{"work", "turn|finish|reload|join --chat ID [--now] | schedule | answer --message ID", map[string]bool{"chat": true, "message": true, "now": false, "ordered": false, "force": false, "new": true, "hide": false, "then": true}, 1, runWork},
	}
}

// usageError is a command line a verb's own checks refuse.
func usageError(e env, verb, format string, a ...any) int {
	fmt.Fprintf(e.stderr, "crosschat %s: %s\n", verb, fmt.Sprintf(format, a...))
	return exitUsage
}

// copyFlags copies each named value flag present in c into args under its
// JSON key (the flag's name with '-' as '_').
func copyFlags(c command, args map[string]any, names ...string) {
	for _, n := range names {
		if v, ok := c.flags[n]; ok {
			args[strings.ReplaceAll(n, "-", "_")] = v
		}
	}
}

// envFlags is the --env values as a map: K=V, or K alone for this process's own value, which then shows in no
// process list.
func envFlags(c command) (map[string]string, error) {
	if len(c.multi["env"]) == 0 {
		return nil, nil
	}
	env := map[string]string{}
	for _, kv := range c.multi["env"] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			v, ok = os.LookupEnv(k)
		}
		if !ok || k == "" {
			return nil, fmt.Errorf("--env %q is neither K=V nor a variable set here", kv)
		}
		env[k] = v
	}
	return env, nil
}

// beforeRest is c's positional arguments before `--`.
func beforeRest(c command) []string {
	return c.positional[:len(c.positional)-len(c.rest)]
}

func runNew(ctx context.Context, e env, c command) int {
	words := beforeRest(c)
	if len(words) > 1 {
		return usageError(e, "new", "takes at most one PROMPT (quote it), got %d", len(words))
	}
	args := map[string]any{}
	copyFlags(c, args, "engine", "name", "directory", "model", "effort", "home", "terminal", "space", "bin")
	if len(words) == 1 {
		args["prompt"] = words[0]
	}
	if f, ok := c.flags["prompt-file"]; ok {
		if len(words) == 1 {
			return usageError(e, "new", "give PROMPT or --prompt-file, not both")
		}
		b, err := readInput(f)
		if err != nil {
			return fail(e, fmt.Errorf("new: read --prompt-file: %w", err))
		}
		args["prompt"] = string(b)
	}
	env, err := envFlags(c)
	if err != nil {
		return usageError(e, "new", "%v", err)
	}
	if env != nil {
		args["env"] = env
	}
	if c.rest != nil {
		args["args"] = c.rest
	}
	if first := c.multi["first"]; first != nil {
		args["first"] = first
	}
	if !secondsFlags(e, c, "new", args, "wait", "settle") {
		return exitUsage
	}
	if c.has("progress") {
		if !c.has("wait") {
			return usageError(e, "new", "--progress needs --wait")
		}
		ctx = progressTo(ctx, e)
	}
	args["attach"] = c.has("attach") // run by showAfter on a terminal, else handed back in the result
	args["here"] = c.has("here")
	if c.has("here") && (c.has("json") || e.data != nil) {
		return usageError(e, "new", "--here makes this process the chat's engine: it prints no --json and serves no MCP client")
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		if c.has("here") {
			return becomeChat(ctx, e, reg, args)
		}
		return showAfter(ctx, e, c, reg, nil, "new", args)
	})
}

// becomeChat is new --here: this process becomes the engine, so the caller keeps its terminal, its signals and its
// exit code. The chat is hosted by this process from now on, so one whose engine ends before its first session is
// closed as lost, and one whose engine cannot be run ends at once.
func becomeChat(ctx context.Context, e env, reg *registry.Registry, args map[string]any) int {
	raw, err := json.Marshal(args)
	if err != nil {
		return fail(e, err)
	}
	res, err := tools.Run(ctx, reg, nil, "new", raw)
	if err != nil {
		return fail(e, err)
	}
	var s shown
	if raw, err = json.Marshal(res.Data); err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err != nil {
		return fail(e, err)
	}
	host := proc.Process{PID: os.Getpid()}
	if host.Start, err = proc.Start(host.PID); err == nil {
		_, err = reg.Set(ctx, s.ChatID, registry.Patch{Host: &host})
	}
	if err == nil {
		err = execHere(s.Run, s.Dir, overlay(os.Environ(), s.Env))
	}
	c, endErr := reg.Get(ctx, s.ChatID)
	if endErr == nil {
		_, endErr = reg.Record(ctx, registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: "failed"})
	}
	return fail(e, fmt.Errorf("new: start chat %s here: %w", s.ChatID, errors.Join(err, endErr)))
}

func runOpen(name string) func(context.Context, env, command) int {
	return func(ctx context.Context, e env, c command) int {
		args := map[string]any{"chat": c.positional[0], "here": onTerminal(e) || c.has("here"), "in_place": c.has("here"), "detached": c.has("detached")}
		copyFlags(c, args, "terminal")
		return withRegistry(ctx, e, func(reg *registry.Registry) int {
			if c.has("detached") {
				return printTool(ctx, e, c, reg, nil, name, args)
			}
			return showAfter(ctx, e, c, reg, nil, name, args)
		})
	}
}

// shown is the part of new's, open's and switch's result this terminal acts on.
type shown struct {
	ChatID string   `json:"chat_id"`
	Attach []string `json:"attach"`
	Run    []string `json:"run"`
	Dir    string   `json:"dir"`
	Env    []string `json:"env"`
}

// showAfter runs a tool that may return a command for this terminal (attach
// to the chat's window, or run the chat here) and execs it when stdout is a
// terminal.
func showAfter(ctx context.Context, e env, c command, reg *registry.Registry, caller *registry.Chat, name string, args map[string]any) int {
	var data any
	if e.data == nil {
		e.data = &data
	}
	onTerm := onTerminal(e)
	var said bytes.Buffer
	stdout := e.stdout
	if onTerm {
		e.stdout = &said // printed unless the terminal is about to show the chat itself
	}
	code := printTool(ctx, e, c, reg, caller, name, args)
	if code != exitDone || !onTerm {
		io.Copy(stdout, &said)
		return code
	}
	raw, err := json.Marshal(*e.data)
	if err != nil {
		return fail(e, err)
	}
	var s shown
	if err := json.Unmarshal(raw, &s); err != nil {
		return fail(e, err)
	}
	switch {
	case len(s.Run) > 0:
		err := execHere(s.Run, s.Dir, overlay(os.Environ(), s.Env))
		io.Copy(stdout, &said) // the exec failed: say which chat was made
		return fail(e, err)
	case len(s.Attach) > 0:
		// tmux refuses to attach inside another tmux while TMUX names it.
		err := execHere(s.Attach, "", slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "TMUX=") }))
		io.Copy(stdout, &said)
		return fail(e, err)
	}
	io.Copy(stdout, &said)
	return exitDone
}

// overlay is base with each K=V of over set, replacing base's own K: exec
// passes duplicates on, and a reader may take the first.
func overlay(base, over []string) []string {
	set := map[string]bool{}
	for _, kv := range over {
		k, _, _ := strings.Cut(kv, "=")
		set[k] = true
	}
	out := make([]string, 0, len(base)+len(over))
	for _, kv := range base {
		if k, _, _ := strings.Cut(kv, "="); !set[k] {
			out = append(out, kv)
		}
	}
	return append(out, over...)
}

// execHere replaces this process with argv; a seam tests replace.
var execHere = func(argv []string, dir string, env []string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if dir != "" {
		if err := os.Chdir(dir); err != nil {
			return err
		}
	}
	return syscall.Exec(path, argv, env)
}

// onTerminal reports whether e's stdout is a terminal a person sees; a seam tests replace.
var onTerminal = func(e env) bool {
	f, ok := e.stdout.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func runCapture(ctx context.Context, e env, c command) int {
	args := map[string]any{"chat": c.positional[0]}
	if v, ok := c.flags["tail"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return usageError(e, "capture", "--tail %q is not a number of lines", v)
		}
		args["tail"] = n
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int { return printTool(ctx, e, c, reg, nil, "capture", args) })
}

func runKeys(ctx context.Context, e env, c command) int {
	if len(c.positional) < 2 {
		return usageError(e, "keys", "takes CHAT and at least one KEY")
	}
	args := map[string]any{"chat": c.positional[0], "keys": c.positional[1:], "literal": c.has("literal"), "capture": c.has("capture")}
	if v, ok := c.flags["delay"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return usageError(e, "keys", "--delay %q is not a number of milliseconds", v)
		}
		args["delay"] = n
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int { return printTool(ctx, e, c, reg, nil, "keys", args) })
}

func runKill(ctx context.Context, e env, c command) int {
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		return printTool(ctx, e, c, reg, nil, "kill", map[string]any{"chat": c.positional[0], "now": c.has("now")})
	})
}

func runExit(ctx context.Context, e env, c command) int {
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		caller, err := callerOf(ctx, reg, c, true)
		if err != nil {
			return fail(e, err)
		}
		return printTool(ctx, e, c, reg, caller, "exit", map[string]any{})
	})
}

// onCaller runs tool name on --chat when given, else on the calling chat.
func onCaller(ctx context.Context, e env, c command, name string, args map[string]any) int {
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		var caller *registry.Chat
		if chat, ok := c.flags["chat"]; ok {
			args["chat"] = chat
		} else {
			var err error
			if caller, err = callerOf(ctx, reg, c, true); err != nil {
				return fail(e, err)
			}
		}
		return printTool(ctx, e, c, reg, caller, name, args)
	})
}

func runReload(ctx context.Context, e env, c command) int {
	if len(beforeRest(c)) != 0 {
		return usageError(e, "reload", "takes no arguments before --; engine arguments follow --")
	}
	args := map[string]any{"new": c.has("new"), "hide": c.has("hide"), "force": c.has("force"), "typed": c.has("typed"), "then": c.multi["then"]}
	copyFlags(c, args, "model", "effort", "home", "directory", "bin")
	env, err := envFlags(c)
	if err != nil {
		return usageError(e, "reload", "%v", err)
	}
	if env != nil {
		args["env"] = env
	}
	if c.rest != nil {
		args["args"] = c.rest
	}
	return onCaller(ctx, e, c, "reload", args)
}

func runBranch(ctx context.Context, e env, c command) int {
	words := beforeRest(c)
	if len(words) > 1 {
		return usageError(e, "branch", "takes at most one PROMPT (quote it), got %d", len(words))
	}
	args := map[string]any{}
	copyFlags(c, args, "name", "directory", "terminal", "space", "home", "bin")
	if len(words) == 1 {
		args["prompt"] = words[0]
	}
	env, err := envFlags(c)
	if err != nil {
		return usageError(e, "branch", "%v", err)
	}
	if env != nil {
		args["env"] = env
	}
	if c.rest != nil {
		args["args"] = c.rest
	}
	return onCaller(ctx, e, c, "branch", args)
}

func runJoin(ctx context.Context, e env, c command) int {
	args := map[string]any{"all": c.has("all")}
	if len(c.positional) > 1 {
		return usageError(e, "join", "takes one CHAT, got %d", len(c.positional))
	}
	if len(c.positional) == 1 {
		args["chat"] = c.positional[0]
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int { return printTool(ctx, e, c, reg, nil, "join", args) })
}

func runSpace(ctx context.Context, e env, c command) int {
	if len(c.positional) > 1 {
		return usageError(e, "space", "takes at most one NAME, got %d", len(c.positional))
	}
	args := map[string]any{"name": ""}
	if len(c.positional) == 1 {
		args["name"] = c.positional[0]
	}
	return onCaller(ctx, e, c, "space", args)
}

// runWork is `work turn|finish|reload|join|schedule|answer`, the body of a detached worker
// (internal/worker starts it); errors go to its log on stderr.
func runWork(ctx context.Context, e env, c command) int {
	chat, ok := c.flags["chat"]
	message, err := strconv.ParseInt(c.flags["message"], 10, 64)
	if c.positional[0] == "answer" && err != nil {
		return usageError(e, "work", "answer needs --message ID")
	}
	if !ok && c.positional[0] != "schedule" && c.positional[0] != "answer" {
		return usageError(e, "work", "--chat is required")
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		var err error
		switch kind := c.positional[0]; kind {
		case "schedule":
			err = tools.WorkSchedule(ctx, reg)
		case "answer":
			err = tools.WorkAnswer(ctx, reg, message)
		case "turn":
			err = tools.WorkTurn(ctx, reg, chat)
		case "finish":
			err = tools.WorkFinish(ctx, reg, chat, c.has("now"))
		case "join":
			err = tools.WorkJoin(ctx, reg, chat)
		case "reload":
			// Without --ordered an older binary started this worker.
			if !c.has("ordered") {
				err = tools.AdoptReload(ctx, reg, chat, registry.ReloadOrder{Force: c.has("force"), New: c.flags["new"], Hide: c.has("hide"), Then: c.multi["then"]})
			}
			if err == nil {
				err = tools.WorkReload(ctx, reg, chat)
			}
		default:
			return usageError(e, "work", "unknown worker %q", kind)
		}
		if err != nil {
			return fail(e, err)
		}
		return exitDone
	})
}
