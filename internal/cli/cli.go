// Package cli is the crosschat command line: the person-facing verbs over
// internal/tools and doctor, and the internal entries engines run.
//
//   - Run: parse and dispatch one command line; the verb table and usage.
//   - flags.go: the flag parser (flags anywhere among the arguments).
//   - internal.go: hook, mcp, watch and tool, the entries engines exec.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/doctor"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
)

// io of one command.
type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	version        string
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
	return []verb{
		{"ls", "[--all] [--engine E] [--directory D] [--json]", map[string]bool{"all": false, "engine": true, "directory": true, "json": false}, 0, runLs},
		{"status", "CHAT [--json]", map[string]bool{"json": false}, 1, chatTool("status")},
		{"last", "CHAT [--json]", map[string]bool{"json": false}, 1, chatTool("last")},
		{"call", "TO MESSAGE [--wait S] [--from CHAT] [--json]", map[string]bool{"wait": true, "from": true, "json": false}, 2, runCall},
		{"whoami", "--chat CHAT [--json]", map[string]bool{"chat": true, "json": false}, 0, runWhoami},
		{"name", "NAME --chat CHAT [--json]", map[string]bool{"chat": true, "json": false}, 1, runName},
		{"doctor", "[--json]", map[string]bool{"json": false}, 0, runDoctor},
		{"version", "", map[string]bool{}, 0, func(_ context.Context, e env, _ command) int {
			fmt.Fprintln(e.stdout, "crosschat", e.version)
			return 0
		}},
		{"hook", "ENGINE", map[string]bool{}, 1, runHook},
		{"mcp", "--engine ENGINE", map[string]bool{"engine": true}, 0, runMCP},
		{"watch", "--engine ENGINE --host-pid PID", map[string]bool{"engine": true, "host-pid": true}, 0, runWatch},
		{"tool", "NAME --engine ENGINE --caller SESSION_ID | tool --list", map[string]bool{"engine": true, "caller": true, "list": false}, -1, runTool},
	}
}

func usage() string {
	var b strings.Builder
	b.WriteString("usage:\n")
	for _, v := range verbs() {
		fmt.Fprintf(&b, "  crosschat %s %s\n", v.name, v.args)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Run runs one command line (without the program name) and returns its exit
// code: 0 done, 1 failed, 2 not understood.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, version string) int {
	e := env{stdin, stdout, stderr, version}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, usage())
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	for _, v := range verbs() {
		if v.name != args[0] {
			continue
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
	fmt.Fprintf(stderr, "crosschat: unknown command %q\n%s\n", args[0], usage())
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
// person-facing verb an error goes to stderr.
func printTool(ctx context.Context, e env, c command, reg *registry.Registry, caller *registry.Chat, name string, args map[string]any) int {
	raw, err := json.Marshal(args)
	if err != nil {
		return fail(e, err)
	}
	res, err := tools.Run(ctx, reg, caller, name, raw)
	if err != nil {
		return fail(e, err)
	}
	if c.has("json") {
		out, err := json.MarshalIndent(res.Data, "", "  ")
		if err != nil {
			return fail(e, err)
		}
		fmt.Fprintln(e.stdout, string(out))
		return 0
	}
	fmt.Fprintln(e.stdout, res.Text)
	return 0
}

func fail(e env, err error) int {
	fmt.Fprintln(e.stderr, "crosschat:", err)
	return 1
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
	args := map[string]any{"all": c.has("all")}
	if v, ok := c.flags["engine"]; ok {
		args["engine"] = v
	}
	if v, ok := c.flags["directory"]; ok {
		args["directory"] = v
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

func runCall(ctx context.Context, e env, c command) int {
	args := map[string]any{"to": c.positional[0], "message": c.positional[1]}
	if v, ok := c.flags["wait"]; ok {
		wait, err := strconv.Atoi(v)
		if err != nil {
			fmt.Fprintf(e.stderr, "crosschat call: --wait %q is not a number of seconds\n", v)
			return 2
		}
		args["wait"] = wait
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		var caller *registry.Chat
		if from, ok := c.flags["from"]; ok {
			chat, err := address.Resolve(ctx, reg, from)
			if err != nil {
				return fail(e, err)
			}
			caller = &chat
		}
		return printTool(ctx, e, c, reg, caller, "call", args)
	})
}

func runWhoami(ctx context.Context, e env, c command) int {
	chat, ok := c.flags["chat"]
	if !ok {
		fmt.Fprintln(e.stderr, "crosschat whoami: --chat is required (a shell is not a chat)")
		return 2
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		caller, err := address.Resolve(ctx, reg, chat)
		if err != nil {
			return fail(e, err)
		}
		return printTool(ctx, e, c, reg, &caller, "whoami", map[string]any{})
	})
}

func runName(ctx context.Context, e env, c command) int {
	chat, ok := c.flags["chat"]
	if !ok {
		fmt.Fprintln(e.stderr, "crosschat name: --chat is required (a shell is not a chat)")
		return 2
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		return printTool(ctx, e, c, reg, nil, "name", map[string]any{"name": c.positional[0], "chat": chat})
	})
}

func runDoctor(ctx context.Context, e env, c command) int {
	path, err := paths.Database()
	if err != nil {
		fmt.Fprintln(e.stdout, "FAIL database:", err)
		return 2
	}
	return doctor.Run(ctx, e.stdout, c.has("json"), e.version, path)
}
