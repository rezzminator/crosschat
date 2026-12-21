// Package mcpserver is `crosschat mcp`: the tools of internal/tools over MCP
// stdio for one engine, the calling chat named per call by the engine, and
// the waker of the engine process this child runs under.
//
//   - Serve: this file.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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
// no waker running.
func Serve(ctx context.Context, reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error, version string, transport mcp.Transport) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "crosschat", Version: version}, nil)
	for _, spec := range tools.Specs {
		server.AddTool(&mcp.Tool{Name: spec.Name, Description: spec.Description, InputSchema: spec.InputSchema}, handler(reg, eng, host, hostErr, spec.Name))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if host != nil {
		go func() {
			err := waker.Run(ctx, reg, eng, *host, eng.Wake)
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
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func handler(reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error, name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.Params.Arguments
		var caller *registry.Chat
		if tools.NeedsCaller(name, args) {
			c, err := callerOf(ctx, reg, eng, host, hostErr, req.Params.GetMeta(), args)
			if err != nil {
				jsonlog.Error("mcp", "caller unknown", "engine", eng.Name(), "tool", name, "error", err.Error())
				return failed(err), nil
			}
			caller = c
		}
		res, err := tools.Run(ctx, reg, caller, name, args)
		if err != nil {
			jsonlog.Error("mcp", "tool failed", "engine", eng.Name(), "tool", name, "error", err.Error())
			return failed(err), nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res.Text}}, StructuredContent: res.Data}, nil
	}
}

func callerOf(ctx context.Context, reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error, meta map[string]any, raw json.RawMessage) (*registry.Chat, error) {
	if host == nil {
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

func failed(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}, IsError: true}
}
