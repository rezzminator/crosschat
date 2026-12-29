// Package mcpserver is `crosschat mcp`: the tools of internal/tools over MCP
// stdio for one engine, the calling chat named per call by the engine, and
// the waker of the engine process this child runs under.
//
//   - Serve: this file.
//   - verbs.go: VerbsCapability, Verb, Verbs: every command-line verb as a
//     tool for a client that declares the capability.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
	"github.com/rezzminator/crosschat/internal/waker"
)

// Serve serves every tool on transport until the client leaves or ctx ends.
// host is the engine process this server runs under; nil when it could not
// be found, which leaves tools that need the caller failing with hostErr and
// no waker running. A client that declares VerbsCapability also gets
// verbs.List as tools, each run through verbs.Run.
func Serve(ctx context.Context, reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error, version string, transport mcp.Transport, verbs Verbs) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "crosschat", Version: version}, nil)
	var model, verbTools []*mcp.Tool
	modelHandlers := map[string]mcp.ToolHandler{}
	for _, spec := range tools.Listed() {
		t := &mcp.Tool{Name: spec.Name, Description: spec.Description, InputSchema: spec.InputSchema}
		model = append(model, t)
		modelHandlers[spec.Name] = handler(reg, eng, host, hostErr, spec.Name)
	}
	verbHandlers := map[string]mcp.ToolHandler{}
	for _, v := range verbs.List {
		verbTools = append(verbTools, verbTool(v))
		verbHandlers[v.Name] = verbHandler(verbs, v)
	}
	added := map[string]bool{}
	for _, t := range append(slices.Clone(model), verbTools...) {
		if added[t.Name] {
			continue
		}
		added[t.Name] = true
		server.AddTool(t, dispatch(modelHandlers[t.Name], verbHandlers[t.Name]))
	}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if lr, ok := res.(*mcp.ListToolsResult); ok && err == nil && method == "tools/list" {
				lr.Tools = listFor(req.GetSession(), model, verbTools)
			}
			return res, err
		}
	})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	waked := make(chan struct{})
	if host == nil {
		close(waked)
	} else {
		go func() {
			defer close(waked)
			err := waker.Run(ctx, reg, eng, *host, eng.Wake, waker.PerformOf(eng))
			if err != nil && !errors.Is(err, context.Canceled) {
				jsonlog.Error("mcp", "waker stopped", "engine", eng.Name(), "error", err.Error())
			} else if err == nil {
				jsonlog.Info("mcp", "host gone: the server stops", "engine", eng.Name(), "host_pid", host.PID)
			}
			// The host is gone: so is this child's reason to serve.
			cancel()
		}()
	}
	err := server.Run(ctx, transport)
	cancel()
	<-waked // a delivery on its way is marked before the process ends
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// dispatch runs a tool name both lists may hold: the verb for a client
// that declared VerbsCapability, else the model tool.
func dispatch(model, verb mcp.ToolHandler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if verb != nil && declaresVerbs(req.Session) {
			return verb(ctx, req)
		}
		if model == nil {
			return failed(fmt.Errorf("unknown tool %q: it is served to clients that declare %s", req.Params.Name, VerbsCapability)), nil
		}
		return model(ctx, req)
	}
}

func handler(reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error, name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.Params.Arguments
		who := func(ctx context.Context, reg *registry.Registry) (*registry.Chat, error) {
			return callerOf(ctx, reg, eng, host, hostErr, req.Params.GetMeta(), args)
		}
		var caller *registry.Chat
		if tools.NeedsCaller(name, args) {
			c, err := who(ctx, reg)
			if err != nil {
				jsonlog.Error("mcp", "caller unknown", "engine", engineName(eng), "tool", name, "error", err.Error())
				return failed(err), nil
			}
			caller = c
		}
		res, err := tools.Run(address.WithSelf(ctx, who), reg, caller, name, args)
		if err != nil {
			jsonlog.Error("mcp", "tool failed", "engine", engineName(eng), "tool", name, "error", err.Error())
			return failed(err), nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res.Text}}, StructuredContent: res.Data}, nil
	}
}

func callerOf(ctx context.Context, reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error, meta map[string]any, raw json.RawMessage) (*registry.Chat, error) {
	if host == nil || eng == nil {
		return nil, fmt.Errorf("the calling chat is unknown: %w", hostErr)
	}
	var args map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fmt.Errorf("arguments: %w", err)
		}
	}
	c, err := eng.Caller(ctx, reg, *host, meta, args)
	if err != nil {
		return nil, fmt.Errorf("the calling chat is unknown: %w", err)
	}
	return c, nil
}

// engineName is eng's name; "none" for a client that is no engine's chat.
func engineName(eng engine.Engine) string {
	if eng == nil {
		return "none"
	}
	return eng.Name()
}

func failed(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}, IsError: true}
}
