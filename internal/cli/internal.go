package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rezzminator/crosschat/internal/capture"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/mcpserver"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/tools"
	"github.com/rezzminator/crosschat/internal/waker"
)

// runHook is `crosschat hook ENGINE`: it never fails its engine, so every
// error is logged and the exit is 0 with nothing printed.
func runHook(ctx context.Context, e env, c command) int {
	if off() {
		return 0
	}
	name := c.positional[0]
	reg, err := open(ctx)
	if err != nil {
		jsonlog.Error("hook", "open registry", "engine", name, "error", err.Error())
		return 0
	}
	defer reg.Close()
	ancestors, err := proc.Ancestors(os.Getpid())
	if err != nil {
		jsonlog.Error("hook", "read ancestors", "engine", name, "error", err.Error())
		return 0
	}
	if err := capture.Hook(ctx, reg, name, e.stdin, e.stdout, ancestors); err != nil {
		jsonlog.Error("hook", "hook not captured", "engine", name, "error", err.Error())
	}
	return 0
}

// off is CROSSCHAT_OFF=1: an engine process crosschat runs for its own
// purpose (a rename of a stored session, a one-shot model call) records
// nothing and serves nothing.
func off() bool { return os.Getenv("CROSSCHAT_OFF") == "1" }

// runCodexScreen is `crosschat codex-screen -- CODEX ARGS...`, what a Codex
// chat's terminal runs.
func runCodexScreen(ctx context.Context, e env, c command) int {
	if len(c.positional) == 0 {
		fmt.Fprintf(e.stderr, "crosschat %s: no command line\n", engine.CodexScreenVerb)
		return 2
	}
	code, err := engine.RunCodexScreen(ctx, c.positional, e.stdin, e.stdout, e.stderr)
	if err != nil {
		return fail(e, err)
	}
	return code
}

// engineFlag reads the required --engine.
func engineFlag(e env, c command, verb string) (engine.Engine, bool) {
	name, ok := c.flags["engine"]
	if !ok {
		fmt.Fprintf(e.stderr, "crosschat %s: --engine is required\n", verb)
		return nil, false
	}
	eng, err := engine.For(name)
	if err != nil {
		fmt.Fprintf(e.stderr, "crosschat %s: %v\n", verb, err)
		return nil, false
	}
	return eng, true
}

// hostOf is the engine process this one runs under.
func hostOf(eng engine.Engine) (proc.Process, error) {
	ancestors, err := proc.Ancestors(os.Getpid())
	if err != nil {
		return proc.Process{}, err
	}
	return eng.Host(ancestors, engine.Home(eng.Name()))
}

// runMCP is `crosschat mcp --engine E`: the MCP server on stdio.
func runMCP(ctx context.Context, e env, c command) int {
	if off() {
		return 0
	}
	// No --engine: a client that is no engine's chat (a program driving
	// crosschat); it gets no waker and no calling chat.
	var eng engine.Engine
	engName := "none"
	hostErr := errors.New("the server runs for no engine (no --engine)")
	if c.has("engine") {
		var ok bool
		if eng, ok = engineFlag(e, c, "mcp"); !ok {
			return 2
		}
		engName = eng.Name()
	}
	reg, err := open(ctx)
	if err != nil {
		jsonlog.Error("mcp", "open registry", "engine", engName, "error", err.Error())
		return fail(e, err)
	}
	defer reg.Close()
	var host *proc.Process
	if eng != nil {
		var found proc.Process
		if found, hostErr = hostOf(eng); hostErr == nil {
			host = &found
		} else {
			jsonlog.Error("mcp", "host unknown", "engine", engName, "error", hostErr.Error())
		}
	}
	if err := mcpserver.Serve(ctx, reg, eng, host, hostErr, e.version, &mcp.StdioTransport{}, mcpVerbs(e.version)); err != nil {
		jsonlog.Error("mcp", "server stopped", "engine", engName, "error", err.Error())
		return fail(e, err)
	}
	return 0
}

// unserved are the verbs no MCP client gets as a tool: the ones that stream
// or block until stopped, the ones that take over a terminal, and the
// entries engines and workers exec.
var unserved = map[string]bool{"stream": true, "watch": true, "open": true, "switch": true, "hook": true, "mcp": true, "tool": true, "work": true, "omp-extension": true, engine.CodexScreenVerb: true}

// mcpVerbs is every request/response verb, from the verb table, as the MCP
// server serves it to a client that declares mcpserver.VerbsCapability.
func mcpVerbs(version string) mcpserver.Verbs {
	var list []mcpserver.Verb
	for _, v := range verbs() {
		if unserved[v.name] {
			continue
		}
		rep := map[string]bool{}
		for f, takes := range v.flags {
			if takes && repeatable[f] {
				rep[f] = true
			}
		}
		list = append(list, mcpserver.Verb{Name: v.name, Usage: v.args, Flags: v.flags, Repeatable: rep})
	}
	return mcpserver.Verbs{List: list, Run: func(ctx context.Context, argv []string) (int, string, any) {
		var out, errOut bytes.Buffer
		var data any
		code := run(ctx, env{stdin: strings.NewReader(""), stdout: &out, stderr: &errOut, version: version, data: &data}, argv)
		text := out.String()
		if code != exitDone {
			text += errOut.String()
		}
		return code, strings.TrimSuffix(text, "\n"), data
	}}
}

// runWatch is `crosschat watch --engine E --host-pid PID`: the line protocol
// of a plugin-hosted engine on stdin and stdout.
func runWatch(ctx context.Context, e env, c command) int {
	if off() {
		return 0
	}
	eng, ok := engineFlag(e, c, "watch")
	if !ok {
		return 2
	}
	pid, err := strconv.Atoi(c.flags["host-pid"])
	if err != nil || pid <= 0 {
		fmt.Fprintf(e.stderr, "crosschat watch: --host-pid %q is not a process id\n", c.flags["host-pid"])
		return 2
	}
	start, err := proc.Start(pid)
	if err != nil {
		jsonlog.Error("watch", "host start", "engine", eng.Name(), "host_pid", pid, "error", err.Error())
		return fail(e, fmt.Errorf("host process %d: %w", pid, err))
	}
	reg, err := open(ctx)
	if err != nil {
		jsonlog.Error("watch", "open registry", "engine", eng.Name(), "error", err.Error())
		return fail(e, err)
	}
	defer reg.Close()
	if err := waker.Watch(ctx, reg, eng, proc.Process{PID: pid, Start: start}, e.stdin, e.stdout); err != nil {
		jsonlog.Error("watch", "stopped", "engine", eng.Name(), "error", err.Error())
		return fail(e, err)
	}
	return 0
}

// runTool is `crosschat tool NAME --engine E --caller SESSION_ID`, the entry
// a plugin-native tool execs: arguments as JSON on stdin, the text result
// (or the error) on stdout. `tool --list` prints every tool's spec as JSON.
func runTool(ctx context.Context, e env, c command) int {
	if c.has("list") {
		if len(c.positional) != 0 {
			fmt.Fprintln(e.stderr, "crosschat tool --list takes no tool name")
			return 2
		}
		out, err := json.MarshalIndent(tools.Listed(), "", "  ")
		if err != nil {
			return fail(e, err)
		}
		fmt.Fprintln(e.stdout, string(out))
		return 0
	}
	if len(c.positional) != 1 {
		fmt.Fprintln(e.stderr, "crosschat tool: one tool name is required")
		return 2
	}
	eng, ok := engineFlag(e, c, "tool")
	if !ok {
		return 2
	}
	name := c.positional[0]
	raw, err := io.ReadAll(io.LimitReader(e.stdin, capture.MaxHookInput))
	if err != nil {
		fmt.Fprintln(e.stdout, "crosschat: read arguments:", err)
		return 1
	}
	reg, err := open(ctx)
	if err != nil {
		fmt.Fprintln(e.stdout, "crosschat:", err)
		return 1
	}
	defer reg.Close()
	res, err := toolFor(ctx, reg, eng, c.flags["caller"], name, raw)
	if err != nil {
		jsonlog.Error("tool", "tool failed", "engine", eng.Name(), "tool", name, "error", err.Error())
		fmt.Fprintln(e.stdout, "crosschat:", err)
		return exitCode(err)
	}
	fmt.Fprintln(e.stdout, res.Text)
	return 0
}
