package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
)

// toolFor runs tool name for the chat of session callerSession, named by the
// engine's Caller.
func toolFor(ctx context.Context, reg *registry.Registry, eng engine.Engine, callerSession, name string, raw json.RawMessage) (tools.Result, error) {
	var caller *registry.Chat
	if tools.NeedsCaller(name, raw) {
		if callerSession == "" {
			return tools.Result{}, fmt.Errorf("%s needs --caller", name)
		}
		host, err := hostOf(eng)
		if err != nil {
			return tools.Result{}, fmt.Errorf("the calling chat is unknown: %w", err)
		}
		var args map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &args); err != nil {
				return tools.Result{}, fmt.Errorf("arguments: %w", err)
			}
		}
		if caller, err = eng.Caller(ctx, reg, host, map[string]any{"session_id": callerSession}, args); err != nil {
			return tools.Result{}, fmt.Errorf("the calling chat is unknown: %w", err)
		}
	}
	return tools.Run(ctx, reg, caller, name, raw)
}
