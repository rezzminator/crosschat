package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// OpenCode is OpenCode: one process hosts many sessions, and its plugin
// (opencode.js) is the whole route in: lines to `crosschat watch` record the
// chats and carry the waker's injects.
type OpenCode struct{}

func (OpenCode) Name() string { return "opencode" }

// Home is $OPENCODE_CONFIG_DIR, else ${XDG_CONFIG_HOME:-$HOME/.config}/opencode.
func (OpenCode) Home() string {
	if dir := os.Getenv("OPENCODE_CONFIG_DIR"); dir != "" {
		return dir
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode")
	}
	return filepath.Join(os.Getenv("HOME"), ".config", "opencode")
}

// Host is the first ancestor: the OpenCode process that spawned this one (the
// plugin's tool entry), its start time read through proc when the chain does
// not carry it. `crosschat watch` never calls it: the plugin passes the pid.
func (OpenCode) Host(ancestors []proc.Process, _ string) (proc.Process, error) {
	if len(ancestors) == 0 {
		return proc.Process{}, errors.New("opencode host: this process has no parent")
	}
	host := ancestors[0]
	if host.Start == "" {
		start, err := proc.Start(host.PID)
		if err != nil {
			return proc.Process{}, fmt.Errorf("opencode host: start time of process %d: %w", host.PID, err)
		}
		host.Start = start
	}
	return host, nil
}

// Refresh changes nothing: the plugin's lines are the refresh.
func (OpenCode) Refresh(context.Context, registry.Chat) (registry.Event, error) {
	return registry.Event{}, nil
}

// Wake always fails: the plugin is the only route into an OpenCode session,
// and the waker reaches it as an inject line of `crosschat watch`.
func (OpenCode) Wake(context.Context, registry.Chat, string) error {
	return errors.New("opencode wake: only the opencode plugin can inject into a session (an inject line of `crosschat watch`)")
}

// Caller is the chat of the session id the tool entry passed with --caller
// (meta "session_id"); a process hosts many sessions, so the host says nothing.
func (OpenCode) Caller(ctx context.Context, reg *registry.Registry, _ proc.Process, meta map[string]any, _ map[string]any) (*registry.Chat, error) {
	session, _ := meta["session_id"].(string)
	if session == "" {
		return nil, errors.New("opencode caller: no session id (the plugin passes --caller)")
	}
	c, found, err := reg.BySession(ctx, "opencode", session)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("opencode caller: no chat recorded for session %s", session)
	}
	return &c, nil
}
