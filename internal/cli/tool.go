package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
)

// toolFor runs tool name for the chat of session callerSession, named by the
// engine's Caller.
func toolFor(ctx context.Context, reg *registry.Registry, eng engine.Engine, callerSession, name string, raw json.RawMessage) (tools.Result, error) {
	who := func(ctx context.Context, reg *registry.Registry) (*registry.Chat, error) {
		if callerSession == "" {
			return nil, fmt.Errorf("%s needs --caller", name)
		}
		host, err := hostOf(eng)
		if err != nil {
			return nil, fmt.Errorf("the calling chat is unknown: %w", err)
		}
		var args map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, fmt.Errorf("arguments: %w", err)
			}
		}
		caller, err := eng.Caller(ctx, reg, host, map[string]any{"session_id": callerSession}, args)
		if err != nil {
			return nil, fmt.Errorf("the calling chat is unknown: %w", err)
		}
		return caller, nil
	}
	var caller *registry.Chat
	if tools.NeedsCaller(name, raw) {
		var err error
		if caller, err = who(ctx, reg); err != nil {
			return tools.Result{}, err
		}
	}
	return tools.Run(address.WithSelf(ctx, who), reg, caller, name, raw)
}
