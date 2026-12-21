// Package terminal drives the screen a chat lives on: spawn a process in a
// detached window, replace it, read its text, press keys, bring it in front,
// move it between spaces, close it. One built-in backend: tmux.
//
//   - Ref, Command, Backend, ErrNoTerminal: the contract.
//   - For, Pick, Here: which backend drives a Ref, which a new chat gets, which pane this process runs in.
//   - tmux.go: the tmux backend and the package's one door to the tmux binary.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Ref names one pane: "tmux:{socket path}:{pane id}". "" is an unknown terminal.
type Ref string

// Command is a process to run in a pane or as a worker.
type Command struct {
	Argv []string
	Env  map[string]string
	Dir  string
}

// ErrNoTerminal is returned for a Ref no backend drives.
var ErrNoTerminal = errors.New("no terminal")

type Backend interface {
	Name() string
	// Spawn runs cmd in a new detached window titled title, in space ("" = the default space).
	Spawn(ctx context.Context, cmd Command, title, space string) (Ref, error)
	// Respawn replaces the process of that pane with cmd, the pane staying where it is.
	Respawn(ctx context.Context, ref Ref, cmd Command) error
	// Capture returns the pane's text: the last tail lines, or all scrollback when tail is 0.
	Capture(ctx context.Context, ref Ref, tail int) (string, error)
	// Keys presses keys in order, pause apart; literal types them as text.
	Keys(ctx context.Context, ref Ref, keys []string, literal bool, pause time.Duration) error
	// Show brings the pane in front of the caller. When the caller's own terminal must attach, it returns the command to exec.
	Show(ctx context.Context, ref Ref, caller Ref) (attach []string, err error)
	// Place moves the pane's window into space, "" = the default space.
	Place(ctx context.Context, ref Ref, space string) error
	Close(ctx context.Context, ref Ref) error
	Alive(ctx context.Context, ref Ref) bool
}

// For is the backend of ref, ErrNoTerminal when none drives it.
func For(ref Ref) (Backend, error) {
	if _, _, ok := splitRef(ref); ok {
		return tmuxBackend{}, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
}

// Pick is the backend for a new chat: "tmux", "none" (nil, nil), or "auto" (tmux when its binary is on PATH, else none).
func Pick(name string) (Backend, error) {
	switch name {
	case "none":
		return nil, nil
	case "tmux":
		if _, err := exec.LookPath(tmuxBin); err != nil {
			return nil, fmt.Errorf("terminal tmux: %w", err)
		}
		return tmuxBackend{}, nil
	case "auto":
		if _, err := exec.LookPath(tmuxBin); err != nil {
			return nil, nil
		}
		return tmuxBackend{}, nil
	}
	return nil, fmt.Errorf("unknown terminal %q: want auto, tmux or none", name)
}

// Here is the pane this process runs in, read from getenv (TMUX, TMUX_PANE); "" when unknown.
func Here(getenv func(string) string) Ref {
	// TMUX is "{socket path},{server pid},{session id}"; the path itself may hold a comma.
	fields := strings.Split(getenv("TMUX"), ",")
	pane := getenv("TMUX_PANE")
	if len(fields) < 3 || pane == "" {
		return ""
	}
	socket := strings.Join(fields[:len(fields)-2], ",")
	if socket == "" {
		return ""
	}
	return Ref("tmux:" + socket + ":" + pane)
}
