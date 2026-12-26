// Package terminal drives the screen a chat lives on: spawn a process in a
// detached window, replace it, read its text, press keys, type a prompt,
// bring it in front, move it between spaces, close it. Two built-in
// backends: tmux and Herdr.
//
//   - Ref, Command, Backend, ErrNoTerminal, ErrUnconfirmed: the contract.
//   - For, Pick, Here, Of: which backend drives a Ref, which a new chat gets, which pane this process or another runs in.
//   - tmux.go: the tmux backend and the package's one door to the tmux binary.
//   - script.go: the one-shot script a launch line too long for a tmux message runs from.
//   - herdr.go: the Herdr backend.
//   - herdr_client.go: the package's one door to a Herdr server's socket.
//   - herdr_keys.go: key names, tmux's spelling to Herdr's, and the text a prompt may hold.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

// Ref names one pane: "tmux:{socket path}:{pane id}" or
// "herdr:{socket path}:{terminal id}". "" is an unknown terminal.
type Ref string

// Visible, as Capture's tail, is the screen as it shows now, without the scrollback above it.
const Visible = math.MinInt

// Command is a process to run in a pane or as a worker.
type Command struct {
	Argv []string
	Env  map[string]string
	Dir  string
	// Hold keeps the last screen of a program that exits at once, for the caller to read; whoever asks ends it.
	// Only a tmux session made for the program holds one.
	Hold bool
}

// ErrNoTerminal is returned for a Ref no backend drives, a pane that is gone
// and a pane the chat's process does not run in.
var ErrNoTerminal = errors.New("no terminal")

// ErrOwnerEnded is an ErrNoTerminal whose cause is that the chat's process
// ended.
var ErrOwnerEnded = fmt.Errorf("%w: the chat's process has ended", ErrNoTerminal)

// ErrSharedWindow is returned by Rename for a window that holds other panes.
var ErrSharedWindow = errors.New("the window holds other panes")

// ErrUnconfirmed is returned by Prompt when the terminal took the prompt but
// never answered: it may have been typed, so it must not be sent again.
var ErrUnconfirmed = errors.New("sent, not confirmed")

// Backend drives one pane at a time. Every act on a Ref first proves the
// pane still holds the chat's process (see For) and fails without touching
// anything when it does not.
type Backend interface {
	Name() string
	// Spawn runs cmd in a new detached window titled title, in space ("" = the default space).
	Spawn(ctx context.Context, cmd Command, title, space string) (Ref, error)
	// Respawn replaces the process of that pane with cmd, the window staying
	// where it is; the returned Ref names the pane from then on.
	Respawn(ctx context.Context, ref Ref, cmd Command) (Ref, error)
	// Capture returns the pane's text: the last tail lines, all scrollback when tail is 0, or the screen alone for Visible.
	Capture(ctx context.Context, ref Ref, tail int) (string, error)
	// Keys presses keys in order, pause apart; literal types them as text.
	Keys(ctx context.Context, ref Ref, keys []string, literal bool, pause time.Duration) error
	// Prompt types text as one prompt, its line breaks kept, and submits it.
	// An ErrUnconfirmed may have been submitted; any other error was not.
	Prompt(ctx context.Context, ref Ref, text string) error
	// Show brings the pane in front of the caller. When the caller's own terminal must attach, it returns the command to exec.
	Show(ctx context.Context, ref Ref, caller Ref) (attach []string, err error)
	// Place moves the pane's window into space, "" = the default space.
	Place(ctx context.Context, ref Ref, space string) error
	Close(ctx context.Context, ref Ref) error
	// Rename titles the pane's window; ErrSharedWindow, the title kept, when the window holds other panes.
	Rename(ctx context.Context, ref Ref, title string) error
	// Alive reports whether the pane still holds its process; a terminal that could not be asked is an error, never false.
	Alive(ctx context.Context, ref Ref) (bool, error)
}

// For is the backend of ref, ErrNoTerminal when none drives it. owner is the
// chat's process, which every act proves to run in the pane; the zero owner
// (a chat whose process is not known yet) leaves the Ref as the only proof.
func For(ref Ref, owner proc.Process) (Backend, error) {
	if _, _, ok := splitRef(ref); ok {
		return tmuxBackend{owner: owner}, nil
	}
	if socket, _, ok := splitHerdrRef(ref); ok {
		return herdrBackend{herdr: herdrClient{socket}, owner: owner}, nil
	}
	return nil, unknownRef(ref)
}

func unknownRef(ref Ref) error { return fmt.Errorf("%w: %q", ErrNoTerminal, string(ref)) }

// Pick is the backend for a new chat: "tmux"; "herdr"; "none" (nil, nil); or
// "auto": the terminal this process runs in, else Herdr when its server runs,
// else tmux when its binary is on PATH, else none. A Herdr that runs but
// cannot be used is an error, never a fall to another terminal.
func Pick(name string) (Backend, error) {
	ctx := context.Background()
	switch name {
	case "none":
		return nil, nil
	case "tmux":
		if _, err := exec.LookPath(tmuxBin); err != nil {
			return nil, fmt.Errorf("terminal tmux: %w", err)
		}
		return tmuxBackend{}, nil
	case "herdr":
		return pickHerdr(ctx)
	case "auto":
		inHerdr, inTmux := os.Getenv("HERDR_ENV") == "1", tmuxHere(os.Getenv) != ""
		if inHerdr && inTmux {
			here, err := Here(ctx, os.Getenv)
			if err != nil {
				return nil, err
			}
			_, _, inHerdr = splitHerdrRef(here)
		}
		if inHerdr || !inTmux {
			b, err := pickHerdr(ctx)
			if err == nil {
				return b, nil
			}
			if inHerdr || !errors.Is(err, errHerdrDown) {
				return nil, err
			}
		}
		if _, err := exec.LookPath(tmuxBin); err != nil {
			return nil, nil
		}
		return tmuxBackend{}, nil
	}
	return nil, fmt.Errorf("unknown terminal %q: want auto, tmux, herdr or none", name)
}

// Here is the pane this process runs in.
func Here(ctx context.Context, getenv func(string) string) (Ref, error) {
	return Of(ctx, proc.Process{PID: os.Getpid()}, getenv)
}

// Of is the pane process p runs in, read from p's own environment (TMUX,
// TMUX_PANE, HERDR_*); "" when it runs in none, an error when Herdr could not
// be asked. One terminal started inside the other leaves both sets of
// variables: the pane whose process is an ancestor of p is the inner one.
func Of(ctx context.Context, p proc.Process, getenv func(string) string) (Ref, error) {
	tmux := tmuxHere(getenv) // the environment is its only proof while no other terminal claims p
	if getenv("HERDR_ENV") != "1" {
		return tmux, nil
	}
	ref, err := herdrOf(ctx, p, getenv)
	if ref != "" {
		return ref, nil
	}
	if err != nil && tmux != "" && tmuxHolds(ctx, p, tmux) {
		return tmux, nil
	}
	if err != nil {
		return "", err
	}
	return tmux, nil
}

// lineageOf is p and its ancestors, the processes whose pane is p's pane; nil
// for the zero process, ErrOwnerEnded for one that ended.
func lineageOf(p proc.Process) (map[int]bool, error) {
	if p.PID == 0 {
		return nil, nil
	}
	if !proc.Alive(p.PID, p.Start) {
		return nil, fmt.Errorf("%w: process %d", ErrOwnerEnded, p.PID)
	}
	up, err := proc.Ancestors(p.PID)
	if err != nil {
		return nil, fmt.Errorf("read the ancestors of process %d: %w", p.PID, err)
	}
	pids := map[int]bool{p.PID: true}
	for _, a := range up {
		pids[a.PID] = true
	}
	return pids, nil
}
