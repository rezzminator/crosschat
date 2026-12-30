package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

const (
	tmuxBin       = "tmux"
	defaultSocket = "crosschat"
	defaultSpace  = "crosschat"
	// submitPause is how long typed text rests before its Enter: Enter right
	// behind typed text reads as part of a paste (run live on Codex) and adds
	// a line break instead of submitting.
	submitPause = time.Second
)

type tmuxBackend struct{ owner proc.Process }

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
	// A server this starts hands its environment to every later window: none is the calling chat's.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"CROSSCHAT_SESSION", "CODEX_THREAD_ID", "PI_SESSION_ID", "PI_SESSION_FILE"}, name)
	})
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

// tmuxHere is the pane TMUX and TMUX_PANE name, "" when they name none.
func tmuxHere(getenv func(string) string) Ref {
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

// tmuxHolds reports whether p runs in ref's pane.
func tmuxHolds(ctx context.Context, p proc.Process, ref Ref) bool {
	_, _, err := tmuxBackend{owner: p}.pane(ctx, ref)
	return err == nil
}

// pane is the server and pane id of ref, once the owner is proven to run in
// it: a tmux server started anew counts its pane ids from %0 again.
func (b tmuxBackend) pane(ctx context.Context, ref Ref) (server []string, pane string, err error) {
	socket, pane, ok := splitRef(ref)
	if !ok {
		return nil, "", unknownRef(ref)
	}
	server = serverOf(socket)
	holders, err := lineageOf(b.owner)
	if err != nil || holders == nil {
		return server, pane, err
	}
	out, err := run(ctx, server, "display-message", "-p", "-t", pane, "#{pane_pid}")
	if err != nil {
		return nil, "", err
	}
	if root, err := strconv.Atoi(out); err != nil || !holders[root] {
		return nil, "", fmt.Errorf("%w: the chat's process %d does not run in %s (pane process %q)", ErrNoTerminal, b.owner.PID, ref, out)
	}
	return server, pane, nil
}

func serverOf(socket string) []string { return []string{"-S", socket} }

func spaceName(space string) string {
	if space == "" {
		return defaultSpace
	}
	return space
}

// command is the arguments that start cmd: -c dir, -e K=V in key order, then
// argv as the program. Past inlineMax the environment and argv go in a one-shot
// script instead, its path returned: the caller removes it when tmux fails.
func command(cmd Command) (args []string, script string, err error) {
	if len(cmd.Argv) == 0 {
		return nil, "", fmt.Errorf("terminal: empty command")
	}
	if cmd.Dir != "" {
		args = append(args, "-c", cmd.Dir)
	}
	dirArgs := len(args)
	keys := make([]string, 0, len(cmd.Env))
	for k := range cmd.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", k+"="+cmd.Env[k])
	}
	args = append(args, cmd.Argv...)
	size := 0
	for _, a := range args {
		size += len(a) + 1
	}
	if size <= inlineMax {
		return args, "", nil
	}
	if script, err = launchScript(cmd); err != nil {
		return nil, "", err
	}
	return append(args[:dirArgs], "/bin/sh", script), script, nil
}

func (tmuxBackend) Spawn(ctx context.Context, cmd Command, title, space string) (Ref, error) {
	tail, script, err := command(cmd)
	if err != nil {
		return "", err
	}
	server, session := own(), spaceName(space)
	format := []string{"-P", "-F", "#{pane_id} #{socket_path}"}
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
		return "", errors.Join(err, removeScript(script))
	}
	pane, socket, ok := strings.Cut(out, " ")
	if !ok || socket == "" || pane == "" {
		return "", errors.Join(fmt.Errorf("terminal: tmux printed %q for the new pane", out), removeScript(script))
	}
	return Ref("tmux:" + socket + ":" + pane), nil
}

func (b tmuxBackend) Respawn(ctx context.Context, ref Ref, cmd Command) (Ref, error) {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return "", err
	}
	tail, script, err := command(cmd)
	if err != nil {
		return "", err
	}
	if _, err := run(ctx, server, append([]string{"respawn-pane", "-k", "-t", pane}, tail...)...); err != nil {
		return "", errors.Join(err, removeScript(script))
	}
	return ref, nil
}

// Capture drops the blank lines tmux pads the screen with below the last text.
func (b tmuxBackend) Capture(ctx context.Context, ref Ref, tail int) (string, error) {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return "", err
	}
	args := []string{"capture-pane", "-p", "-J", "-t", pane}
	if tail != Visible {
		if tail < 0 {
			return "", fmt.Errorf("terminal: negative tail %d", tail)
		}
		args = append(args, "-S", "-")
	}
	out, err := run(ctx, server, args...)
	if err != nil {
		return "", err
	}
	return lastLines(out, tail), nil
}

// lastLines is the last tail lines of a screen, all of them for 0, without the blank ones below its last text.
func lastLines(screen string, tail int) string {
	lines := strings.Split(strings.TrimRight(screen, "\n \t"), "\n")
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return strings.Join(lines, "\n")
}

func (b tmuxBackend) Keys(ctx context.Context, ref Ref, keys []string, literal bool, pause time.Duration) error {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	return each(ctx, keys, pause, func(key string) error { return tmuxKey(ctx, server, pane, key, literal) })
}

func tmuxKey(ctx context.Context, server []string, pane, key string, literal bool) error {
	args := []string{"send-keys", "-t", pane}
	if literal {
		args = append(args, "-l")
	}
	_, err := run(ctx, server, append(args, "--", key)...)
	return err
}

// each runs press on every key in order, pause apart.
func each(ctx context.Context, keys []string, pause time.Duration, press func(string) error) error {
	for i, key := range keys {
		if i > 0 && pause > 0 {
			if err := rest(ctx, pause); err != nil {
				return err
			}
		}
		if err := press(key); err != nil {
			return err
		}
	}
	return nil
}

func rest(ctx context.Context, pause time.Duration) error {
	select {
	case <-time.After(pause):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Prompt types text line by line: a line break is Ctrl+J (a newline in a
// composer; Enter would submit), then Enter.
func (b tmuxBackend) Prompt(ctx context.Context, ref Ref, text string) error {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if i > 0 {
			if err := tmuxKey(ctx, server, pane, "C-j", false); err != nil {
				return err
			}
		}
		if line == "" {
			continue
		}
		if err := tmuxKey(ctx, server, pane, line, true); err != nil {
			return err
		}
	}
	if err := rest(ctx, submitPause); err != nil {
		return err
	}
	return tmuxKey(ctx, server, pane, "Enter", false)
}

func (b tmuxBackend) Show(ctx context.Context, ref Ref, caller Ref) ([]string, error) {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return nil, err
	}
	socket, _, _ := splitRef(ref)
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

func (b tmuxBackend) Place(ctx context.Context, ref Ref, space string) error {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	session := spaceName(space)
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

// windowRunes is the longest window name a tab shows whole.
const windowRunes = 24

// windowName is title as a tmux window shows it.
func windowName(title string) string {
	if runes := []rune(title); len(runes) > windowRunes {
		return string(runes[:windowRunes])
	}
	return title
}

func (b tmuxBackend) Rename(ctx context.Context, ref Ref, title string) error {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	panes, err := run(ctx, server, "display-message", "-p", "-t", pane, "#{window_panes}")
	if err != nil {
		return err
	}
	if panes != "1" {
		return ErrSharedWindow
	}
	_, err = run(ctx, server, "rename-window", "-t", pane, "--", windowName(title))
	return err
}

func (b tmuxBackend) Close(ctx context.Context, ref Ref) error {
	server, pane, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	_, err = run(ctx, server, "kill-window", "-t", pane)
	return err
}

// Alive is false for a pane that does not exist and for one whose process has exited, a server that is gone included.
func (b tmuxBackend) Alive(ctx context.Context, ref Ref) (bool, error) {
	server, pane, err := b.pane(ctx, ref)
	var out string
	if err == nil {
		out, err = run(ctx, server, "display-message", "-p", "-t", pane, "#{pane_dead}")
	}
	if err != nil {
		for _, gone := range []string{"no server running", "server exited", "lost server", "No such file or directory", "Connection refused", "can't find"} {
			if strings.Contains(err.Error(), gone) && ctx.Err() == nil {
				return false, nil
			}
		}
		if errors.Is(err, ErrNoTerminal) {
			return false, nil
		}
		return false, err
	}
	dead, err := strconv.Atoi(out)
	return err == nil && dead == 0, nil // tmux prints nothing for a pane it does not have
}
