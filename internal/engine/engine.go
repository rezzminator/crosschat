// Package engine holds everything engine-specific in Go behind one interface:
// how to find a chat's host process, refresh what the engine knows of a
// chat, wake a chat with text, and name the chat a tool call came from.
//
//   - Engine, For, Home: this file; For is the only lookup.
//   - adopt.go: Adopter, the chat of a process no hook reported, per engine.
//   - capability.go: what an engine may add: Launcher, Interrupter, Renamer and the rest.
//   - input.go: InputFree, whether text typed into a chat's screen is a prompt of its own.
//   - claude.go: Claude Code (sessions files, the messaging socket).
//   - codex.go: Codex (session_index.jsonl names, `codex queue`).
//   - codexserver.go: what a Codex app server does for the thread it runs.
//   - codexscreen.go: RunCodexScreen, a Codex screen on an app server of its own.
//   - opencode.go: OpenCode (the plugin's lines; Wake always fails, the waker injects).
//   - omp.go: omp (its extension's lines, as OpenCode's plugin; the extension goes with every launch).
package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Engine is one engine's adapter.
type Engine interface {
	Name() string
	// Host finds the engine process hosting the session a hook or child belongs to.
	Host(ancestors []proc.Process, home string) (proc.Process, error)
	// Refresh reads what the engine itself knows of one running chat (name, state, wake handle).
	// An event of Kind 0 is no change.
	Refresh(ctx context.Context, c registry.Chat) (registry.Event, error)
	// Wake injects text into a running chat so that it starts, or queues into, a turn.
	Wake(ctx context.Context, c registry.Chat, text string) error
	// Caller names the chat a tool call came from.
	Caller(ctx context.Context, reg *registry.Registry, host proc.Process, meta map[string]any, args map[string]any) (*registry.Chat, error)
}

// SessionLister is an engine that keeps its own list of running sessions,
// which doctor compares with the registry.
type SessionLister interface {
	RunningSessions(home string) ([]string, error)
}

// Resumer is an engine whose host can open an existing session that no hook
// announces until its first prompt; Resumed names that session from the
// host's command line, "" when the host resumes none.
type Resumer interface {
	Resumed(host proc.Process) string
}

// ServerSharer is an engine some of whose chats run their hooks and MCP
// children under one background server: such a host is no chat's own process.
type ServerSharer interface {
	SharedServer(host proc.Process) bool
}

// ErrNotBuilt marks an engine adapter whose part is not built yet.
var ErrNotBuilt = errors.New("not built yet")

var engines = map[string]Engine{
	"claude":   Claude{},
	"codex":    Codex{},
	"opencode": OpenCode{},
	"omp":      OMP{},
}

// For is the engine of name.
func For(name string) (Engine, error) {
	if e, ok := engines[name]; ok {
		return e, nil
	}
	return nil, fmt.Errorf("unknown engine %q (want claude, codex, opencode or omp)", name)
}

// Home is the engine home this process sees for engine name: the directory
// the engine keeps its sessions in.
func Home(name string) string {
	e, err := For(name)
	if err != nil {
		return ""
	}
	if h, ok := e.(interface{ Home() string }); ok {
		return h.Home()
	}
	return ""
}
