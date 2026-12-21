package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	tmuxBin       = "tmux"
	defaultSocket = "crosschat"
	defaultSpace  = "crosschat"
)

type tmuxBackend struct{}

func (tmuxBackend) Name() string { return "tmux" }

// splitRef reads "tmux:{socket path}:{pane id}"; the pane id is after the last colon.
func splitRef(ref Ref) (socket, pane string, ok bool) {
	rest, found := strings.CutPrefix(string(ref), "tmux:")
	i := strings.LastIndex(rest, ":")
	if !found || i <= 0 || !strings.HasPrefix(rest[i+1:], "%") {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// run is the package's one door to the tmux binary: server selects the tmux server
// (-L name or -S path), the output is trimmed of its final newline.
func run(ctx context.Context, server []string, args ...string) (string, error) {
	full := append(append([]string{}, server...), args...)
	cmd := exec.CommandContext(ctx, tmuxBin, full...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("tmux %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// own is crosschat's own server: `-L crosschat`, or the server CROSSCHAT_TMUX_SOCKET names
// (a path when it holds a slash).
func own() []string {
	name := os.Getenv("CROSSCHAT_TMUX_SOCKET")
	switch {
	case name == "":
		return []string{"-L", defaultSocket}
	case strings.Contains(name, "/"):
		return []string{"-S", name}
	}
	return []string{"-L", name}
}

func serverOf(socket string) []string { return []string{"-S", socket} }

func spaceName(space string) string {
	if space == "" {
		return defaultSpace
	}
	return space
}

// command is the arguments that start cmd: -c dir, -e K=V in key order, then argv as the program.
func command(cmd Command) ([]string, error) {
	if len(cmd.Argv) == 0 {
		return nil, fmt.Errorf("terminal: empty command")
	}
	var args []string
	if cmd.Dir != "" {
		args = append(args, "-c", cmd.Dir)
	}
	keys := make([]string, 0, len(cmd.Env))
	for k := range cmd.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", k+"="+cmd.Env[k])
	}
	return append(args, cmd.Argv...), nil
}

func (tmuxBackend) Spawn(ctx context.Context, cmd Command, title, space string) (Ref, error) {
	tail, err := command(cmd)
	if err != nil {
		return "", err
	}
	server, session := own(), spaceName(space)
	format := []string{"-P", "-F", "#{socket_path}\t#{pane_id}"}
	newWindow := append(append([]string{"new-window", "-d", "-t", "=" + session + ":", "-n", title}, format...), tail...)
	newSession := append(append([]string{"new-session", "-d", "-s", session, "-n", title}, format...), tail...)
	var out string
	if _, herr := run(ctx, server, "has-session", "-t", "="+session); herr == nil {
		out, err = run(ctx, server, newWindow...)
	} else if out, err = run(ctx, server, newSession...); err != nil {
		// A concurrent spawn may have created the session between the check and here.
		out, err = run(ctx, server, newWindow...)
	}
	if err != nil {
		return "", err
	}
	socket, pane, ok := strings.Cut(out, "\t")
	if !ok || socket == "" || pane == "" {
		return "", fmt.Errorf("terminal: tmux printed %q for the new pane", out)
	}
	return Ref("tmux:" + socket + ":" + pane), nil
}

func (tmuxBackend) Respawn(ctx context.Context, ref Ref, cmd Command) error {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
	}
	tail, err := command(cmd)
	if err != nil {
		return err
	}
	_, err = run(ctx, serverOf(socket), append([]string{"respawn-pane", "-k", "-t", pane}, tail...)...)
	return err
}

// Capture drops the blank lines tmux pads the screen with below the last text.
func (tmuxBackend) Capture(ctx context.Context, ref Ref, tail int) (string, error) {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
	}
	if tail < 0 {
		return "", fmt.Errorf("terminal: negative tail %d", tail)
	}
	out, err := run(ctx, serverOf(socket), "capture-pane", "-p", "-J", "-S", "-", "-t", pane)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(out, "\n \t"), "\n")
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return strings.Join(lines, "\n"), nil
}

func (tmuxBackend) Keys(ctx context.Context, ref Ref, keys []string, literal bool, pause time.Duration) error {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
	}
	for i, key := range keys {
		if i > 0 && pause > 0 {
			select {
			case <-time.After(pause):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		args := []string{"send-keys", "-t", pane}
		if literal {
			args = append(args, "-l")
		}
		if _, err := run(ctx, serverOf(socket), append(args, "--", key)...); err != nil {
			return err
		}
	}
	return nil
}

func (tmuxBackend) Show(ctx context.Context, ref Ref, caller Ref) ([]string, error) {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
	}
	server := serverOf(socket)
	if _, err := run(ctx, server, "select-window", "-t", pane); err != nil {
		return nil, err
	}
	if _, err := run(ctx, server, "select-pane", "-t", pane); err != nil {
		return nil, err
	}
	if callerSocket, callerPane, ok := splitRef(caller); ok && callerSocket == socket {
		client, err := callerClient(ctx, server, callerPane)
		if err != nil {
			return nil, err
		}
		_, err = run(ctx, server, "switch-client", "-c", client, "-t", pane)
		return nil, err
	}
	return []string{tmuxBin, "-S", socket, "attach", "-t", pane}, nil
}

// callerClient is a tmux client attached to the session of the caller's pane.
func callerClient(ctx context.Context, server []string, pane string) (string, error) {
	out, err := run(ctx, server, "list-clients", "-t", pane, "-F", "#{client_name}")
	if err != nil {
		return "", err
	}
	client, _, _ := strings.Cut(out, "\n")
	if client == "" {
		return "", fmt.Errorf("terminal: no tmux client is attached to the session of pane %s", pane)
	}
	return client, nil
}

func (tmuxBackend) Place(ctx context.Context, ref Ref, space string) error {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
	}
	server, session := serverOf(socket), spaceName(space)
	current, err := run(ctx, server, "display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		return err
	}
	if current == session {
		return nil
	}
	placeholder := ""
	if _, err := run(ctx, server, "has-session", "-t", "="+session); err != nil {
		// A session cannot be empty: create it with one window, then drop that window once the pane's has moved in.
		if placeholder, err = run(ctx, server, "new-session", "-d", "-s", session, "-P", "-F", "#{window_id}"); err != nil {
			return err
		}
	}
	_, err = run(ctx, server, "move-window", "-d", "-s", pane, "-t", "="+session+":")
	if placeholder != "" {
		// killed whether the move worked or not: a failed move would leave the new session holding only it
		if _, kerr := run(ctx, server, "kill-window", "-t", placeholder); kerr != nil {
			err = errors.Join(err, kerr)
		}
	}
	return err
}

func (tmuxBackend) Close(ctx context.Context, ref Ref) error {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNoTerminal, string(ref))
	}
	_, err := run(ctx, serverOf(socket), "kill-window", "-t", pane)
	return err
}

// Alive is false for a pane that does not exist and for one whose process has exited, a server that is gone included.
func (tmuxBackend) Alive(ctx context.Context, ref Ref) bool {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return false
	}
	out, err := run(ctx, serverOf(socket), "display-message", "-p", "-t", pane, "#{pane_dead}")
	dead, perr := strconv.Atoi(out)
	return err == nil && perr == nil && dead == 0
}
