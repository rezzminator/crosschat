// Package cli is the crosschat command line: the person-facing verbs over
// internal/tools and doctor, and the internal entries engines run.
//
//   - Run: parse and dispatch one command line; the verb table and usage.
//   - flags.go: the flag parser (flags anywhere among the arguments).
//   - exit.go: the exit codes and the one error-to-code door.
//   - messaging.go: call, ask, status, schedule and watch, the verbs that send and wait.
//   - internal.go: hook, mcp, the engine watch entry and tool, the entries engines exec.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/doctor"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
)

// io of one command.
type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	version        string
	data           *any // when set, printTool stores the tool's structured result here (the MCP verb tools)
}

// verb is one command: its usage line, its flags (true = takes a value), how
// many positional arguments it takes, and what it runs.
type verb struct {
	name, args string
	flags      map[string]bool
	positional int
	run        func(ctx context.Context, e env, c command) int
}

// errUsage marks a command line that does not parse; Run exits 2 on it.
var errUsage = errors.New("usage")

func verbs() []verb {
	return append([]verb{
		{"ls", "[--all] [--killed] [--uncapped] [--engine E] [--directory D] [--session S]... [--json]", map[string]bool{"all": false, "killed": false, "uncapped": false, "engine": true, "directory": true, "session": true, "json": false}, 0, runLs},
		{"status", "CHAT [--json]", map[string]bool{"json": false}, 1, runStatus},
		{"last", "CHAT [--json]", map[string]bool{"json": false}, 1, chatTool("last")},
		{"call", "[--force-now] [--then MSG]... [--wait S] [--wake] [--from CHAT] [--json] {TO | --to TO[,TO...]} {MESSAGE | --file PATH}", map[string]bool{"force-now": false, "then": true, "file": true, "to": true, "wait": true, "wake": false, "from": true, "json": false}, -1, runCall},
		{"ask", "[--timeout S] [--settle S] [--now] [--progress] [--json] TO MESSAGE", map[string]bool{"progress": false, "timeout": true, "settle": true, "now": false, "json": false}, 2, runAsk},
		{"watch", "TARGET|GLOB... [--transitions [--no-working] [--quiet-after S]] [--idle-after S] [--on-idle CMD] [--on-exit CMD] [--once] [--poll S]", watchFlags, -1, runWatchVerb},
		{"schedule", "set {--every INTERVAL [--in DELAY | --at TIME] | --in DELAY | --at TIME} --prompt TEXT [--chat CHAT] [--wake] [CHAT] | ls [--fired] [--json] | rm ID", map[string]bool{"fired": false, "every": true, "in": true, "at": true, "prompt": true, "chat": true, "wake": false, "json": false}, -1, runSchedule},
		{"whoami", "[--chat CHAT] [--json]", map[string]bool{"chat": true, "json": false}, 0, runWhoami},
		{"name", "NAME [--chat CHAT] [--json]", map[string]bool{"chat": true, "json": false}, 1, runName},
		{"link", "add NAME --host HOST [--bin PATH] | ls | test [NAME] | rename OLD NEW | rm NAME | self [NAME]", linkVerbFlags, -1, runLink},
		{"read", "CHAT|TRANSCRIPT_PATH [--tail N] [--condensed] [--json]", map[string]bool{"tail": true, "condensed": false, "json": false}, 1, runRead},
		{"stream", "CHAT|TRANSCRIPT_PATH [--filter REGEX] [--margin N] [--from-start] [--raw] [--no-follow]", map[string]bool{"filter": true, "margin": true, "from-start": false, "raw": false, "no-follow": false}, 1, runStream},
		{"find", "EXCERPT_FILE [--json] [--also-home DIR]...", map[string]bool{"json": false, "also-home": true}, 1, runFind},
		{"history", "SESSION_ID_PREFIX|TRANSCRIPT_PATH [MESSAGES] [--project SLUG]", map[string]bool{"project": true}, -1, runHistory},
		{"save", "FILE [--chat CHAT | --transcript PATH] [--json]", map[string]bool{"chat": true, "transcript": true, "json": false}, 1, runSave},
		{"recover", "THREAD_ID|ROLLOUT_PATH", map[string]bool{}, 1, runRecover},
		{"doctor", "[--json] [--since TIME]", map[string]bool{"json": false, "since": true}, 0, runDoctor},
		{"version", "", map[string]bool{}, 0, func(_ context.Context, e env, _ command) int {
			fmt.Fprintln(e.stdout, "crosschat", e.version)
			return 0
		}},
		{engine.CodexScreenVerb, "-- CODEX_COMMAND_LINE", map[string]bool{}, -1, runCodexScreen},
		{"hook", "ENGINE", map[string]bool{}, 1, runHook},
		{"mcp", "[--engine ENGINE]", map[string]bool{"engine": true}, 0, runMCP},
		{"tool", "NAME --engine ENGINE --caller SESSION_ID | --list", map[string]bool{"engine": true, "caller": true, "list": false}, -1, runTool},
	}, lifecycleVerbs()...)
}

func usage() string {
	var b strings.Builder
	b.WriteString("usage: crosschat COMMAND [OPTIONS]\n  Help: crosschat help COMMAND  or  crosschat COMMAND --help\n")
	for _, v := range verbs() {
		fmt.Fprintf(&b, "  crosschat %s %s\n", v.name, v.args)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Run runs one command line (without the program name). See exit.go for exit codes.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, version string) int {
	if self, err := os.Executable(); err == nil { // without it Codex screens start with no server of their own
		engine.Self = engine.LinkedBinary(self)
	}
	if err := engine.LeaveOMPShell(); err != nil {
		jsonlog.Error("cli", "the marks of an omp shell stay in the environment", "error", err.Error())
	}
	defer engine.Linger() // the one exit of every command, a cancelled one's too
	return run(ctx, env{stdin: stdin, stdout: stdout, stderr: stderr, version: version}, args)
}

// run is Run over e.
func run(ctx context.Context, e env, args []string) int {
	stdout, stderr := e.stdout, e.stderr
	help := len(args) > 0 && (args[0] == "help" || helpFlag(args[0]))
	if help {
		args = args[1:]
	}
	if len(args) == 0 {
		if !help {
			fmt.Fprintln(stderr, usage())
			return exitUsage
		}
		fmt.Fprintln(stdout, usage())
		return exitDone
	}
	for _, v := range verbs() {
		if v.name != args[0] {
			continue
		}
		// Even ls can fan out over SSH. Recognize help before touching a link.
		if help || v.wantsHelp(args[1:]) {
			return v.help(e, args[1:], help)
		}
		ctx, args, code, done := v.routeLinks(address.WithSelf(ctx, detectCaller), e, args)
		if done {
			return code
		}
		c, err := parse(args[1:], v.flags)
		if err == nil && v.positional >= 0 && len(c.positional) != v.positional {
			err = fmt.Errorf("%s takes %d argument(s), got %d", v.name, v.positional, len(c.positional))
		}
		if err != nil {
			fmt.Fprintf(stderr, "crosschat %s: %v\nusage: crosschat %s %s\n", v.name, err, v.name, v.args)
			return 2
		}
		return v.run(ctx, e, c)
	}
	fmt.Fprintf(stderr, "crosschat: unknown command %q; run crosschat --help for the command list\n", args[0])
	return 2
}

// open opens the registry at its one path.
func open(ctx context.Context) (*registry.Registry, error) {
	path, err := paths.Database()
	if err != nil {
		return nil, err
	}
	return registry.Open(ctx, path)
}

// printTool runs tool name with args for caller and prints its result; for a
// person-facing verb an error goes to stderr. A result that comes with its
// error (tools.PartialError: the answer of an ask that was superseded, the
// lines of a call some receivers did not take) is printed before the error.
func printTool(ctx context.Context, e env, c command, reg *registry.Registry, caller *registry.Chat, name string, args map[string]any) int {
	raw, err := json.Marshal(args)
	if err != nil {
		return fail(e, err)
	}
	res, err := tools.Run(ctx, reg, caller, name, raw)
	var partial *tools.PartialError
	if errors.As(err, &partial) {
		res.Text = partial.Text
	} else if err != nil {
		return fail(e, err)
	}
	if e.data != nil {
		*e.data = res.Data
	}
	if c.has("json") {
		out, merr := json.MarshalIndent(res.Data, "", "  ")
		if merr != nil {
			return fail(e, merr)
		}
		fmt.Fprintln(e.stdout, string(out))
	} else if res.Text != "" || err == nil {
		fmt.Fprintln(e.stdout, res.Text)
	}
	if err != nil {
		return fail(e, err)
	}
	return exitDone
}

// fail prints err and returns the exit code it stands for.
func fail(e env, err error) int {
	fmt.Fprintln(e.stderr, "crosschat:", err)
	return exitCode(err)
}

// readInput reads a file a verb takes its text from: a regular file of at
// most registry.MaxBody bytes. These verbs also run inside the MCP child that
// wakes the chat, where a FIFO or a device would block or fill it.
func readInput(path string) ([]byte, error) { return readFile(path, registry.MaxBody) }

// readFile reads a regular file of at most limit bytes.
func readFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s is %d bytes, over the %d-byte limit", path, info.Size(), limit)
	}
	return io.ReadAll(io.LimitReader(f, limit+1))
}

// withRegistry opens the registry for run and closes it after.
func withRegistry(ctx context.Context, e env, run func(*registry.Registry) int) int {
	reg, err := open(ctx)
	if err != nil {
		return fail(e, err)
	}
	defer reg.Close()
	return run(reg)
}

func runLs(ctx context.Context, e env, c command) int {
	args := map[string]any{"all": c.has("all"), "killed": c.has("killed"), "uncapped": c.has("uncapped")}
	if v, ok := c.flags["engine"]; ok {
		args["engine"] = v
	}
	if v, ok := c.flags["directory"]; ok {
		args["directory"] = v
	}
	if sessions := c.multi["session"]; len(sessions) > 0 {
		args["session"] = sessions
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int { return printTool(ctx, e, c, reg, nil, "ls", args) })
}

func chatTool(name string) func(context.Context, env, command) int {
	return func(ctx context.Context, e env, c command) int {
		return withRegistry(ctx, e, func(reg *registry.Registry) int {
			return printTool(ctx, e, c, reg, nil, name, map[string]any{"chat": c.positional[0]})
		})
	}
}

func runWhoami(ctx context.Context, e env, c command) int {
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		caller, err := callerOf(ctx, reg, c, true)
		if err != nil {
			return fail(e, err)
		}
		return printTool(ctx, e, c, reg, caller, "whoami", map[string]any{})
	})
}

func runName(ctx context.Context, e env, c command) int {
	return onCaller(ctx, e, c, "name", map[string]any{"name": c.positional[0]})
}

func runDoctor(ctx context.Context, e env, c command) int {
	var since time.Time // zero: doctor's own default
	if v, ok := c.flags["since"]; ok {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			fmt.Fprintf(e.stderr, "doctor: --since %s is not RFC3339 UTC\n", v)
			return 2
		}
		since = t
	}
	path, err := paths.Database()
	if err != nil {
		fmt.Fprintln(e.stderr, "doctor: database:", err)
		return 2
	}
	return doctor.Run(ctx, e.stdout, e.stderr, c.has("json"), e.version, path, since)
}
