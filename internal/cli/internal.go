package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"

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
	eng, ok := engineFlag(e, c, "mcp")
	if !ok {
		return 2
	}
	reg, err := open(ctx)
	if err != nil {
		jsonlog.Error("mcp", "open registry", "engine", eng.Name(), "error", err.Error())
		return fail(e, err)
	}
	defer reg.Close()
	var host *proc.Process
	found, hostErr := hostOf(eng)
	if hostErr == nil {
		host = &found
	} else {
		jsonlog.Error("mcp", "host unknown", "engine", eng.Name(), "error", hostErr.Error())
	}
	if err := mcpserver.Serve(ctx, reg, eng, host, hostErr, e.version, &mcp.StdioTransport{}); err != nil {
		jsonlog.Error("mcp", "server stopped", "engine", eng.Name(), "error", err.Error())
		return fail(e, err)
	}
	return 0
}

// runWatch is `crosschat watch --engine E --host-pid PID`: the line protocol
// of a plugin-hosted engine on stdin and stdout.
func runWatch(ctx context.Context, e env, c command) int {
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
		out, err := json.MarshalIndent(tools.Specs, "", "  ")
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
		return 1
	}
	fmt.Fprintln(e.stdout, res.Text)
	return 0
}
