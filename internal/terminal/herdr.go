package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

// herdrTerminal begins every Herdr terminal id. A Ref holds the terminal id,
// never the pane id: a restarted server gives its old pane ids to new shells,
// while a terminal id lives and dies with one process and follows it through moves.
const herdrTerminal = "term_"

// herdrScrollback is the most lines pane.read returns.
// shortcut: a capture reaches back herdrScrollback lines; raise it when Herdr serves more.
const herdrScrollback = 1000

// respawnGrace is how long a replaced process gets to end on its own; tests shorten it.
var respawnGrace = 5 * time.Second

// respawnGate starts a new process only once the ones it replaces are gone, so
// two never work on one session; it gives up after 15 s, and at once when its
// command does not exist. Usage: sh -c {gate} sh "{pid} {pid}" {argv}
const respawnGate = `pids=$1; shift
command -v "$1" >/dev/null || exit 127
i=0
for p in $pids; do while kill -0 "$p" 2>/dev/null; do i=$((i+1)); [ $i -gt 300 ] && exit 1; sleep 0.05; done; done
exec "$@"`

type herdrBackend struct {
	herdr herdrClient
	owner proc.Process
}

func (herdrBackend) Name() string { return "herdr" }

// splitHerdrRef reads "herdr:{socket path}:{terminal id}"; the id is after the last colon.
func splitHerdrRef(ref Ref) (socket, terminal string, ok bool) {
	rest, found := strings.CutPrefix(string(ref), "herdr:")
	i := strings.LastIndex(rest, ":")
	if !found || i <= 0 || !strings.HasPrefix(rest[i+1:], herdrTerminal) || len(rest[i+1:]) == len(herdrTerminal) {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

func (b herdrBackend) ref(p herdrPane) Ref {
	return Ref("herdr:" + b.herdr.socket + ":" + p.TerminalID)
}

func pickHerdr(ctx context.Context) (Backend, error) {
	socket, err := herdrSocket(os.Getenv)
	if err != nil {
		return nil, err
	}
	b := herdrBackend{herdr: herdrClient{socket}}
	if err := b.herdr.usable(ctx); err != nil {
		return nil, fmt.Errorf("terminal herdr: %w", err)
	}
	return b, nil
}

// herdrOf is the Herdr pane p runs in: the one HERDR_PANE_ID
// names when it proves right, else any that does; "" when none does.
func herdrOf(ctx context.Context, p proc.Process, getenv func(string) string) (Ref, error) {
	socket, err := herdrSocket(getenv)
	if err != nil {
		return "", err
	}
	pids, err := lineageOf(p)
	if err != nil {
		return "", err
	}
	b := herdrBackend{herdr: herdrClient{socket}}
	var pane herdrPane
	if err = b.herdr.usable(ctx); err == nil {
		if named, gerr := b.herdr.pane(ctx, getenv("HERDR_PANE_ID")); gerr == nil {
			pane, err = b.herdr.holding(ctx, []herdrPane{named}, pids)
		} else if !refusedAs(gerr, "pane_not_found") {
			err = gerr
		}
	}
	if err == nil && pane.TerminalID == "" {
		var all []herdrPane
		if all, err = b.herdr.panes(ctx); err == nil {
			pane, err = b.herdr.holding(ctx, all, pids)
		}
	}
	switch {
	case errors.Is(err, errHerdrDown): // no server, so no pane: the variables were inherited
		return "", nil
	case err != nil:
		return "", fmt.Errorf("find the pane of process %d: %w", p.PID, err)
	case pane.TerminalID == "":
		return "", nil
	}
	return b.ref(pane), nil
}

// pane is where ref's terminal shows now, once the owner is proven to run in
// it. A server handoff gives every terminal a new id, so an owner that lives
// in another pane is followed there.
func (b herdrBackend) pane(ctx context.Context, ref Ref) (herdrPane, error) {
	_, terminal, ok := splitHerdrRef(ref)
	if !ok {
		return herdrPane{}, unknownRef(ref)
	}
	holders, err := lineageOf(b.owner)
	if err != nil {
		return herdrPane{}, err
	}
	if err := b.herdr.usable(ctx); err != nil {
		return herdrPane{}, err
	}
	all, err := b.herdr.panes(ctx)
	if err != nil {
		return herdrPane{}, err
	}
	var named []herdrPane
	for _, p := range all {
		if p.TerminalID == terminal {
			named = append(named, p)
		}
	}
	if holders == nil {
		if len(named) == 0 {
			return herdrPane{}, fmt.Errorf("%w: %s is gone: its process ended, or Herdr was restarted", ErrNoTerminal, ref)
		}
		return named[0], nil
	}
	p, err := b.herdr.holding(ctx, append(named, all...), holders)
	if err == nil && p.PaneID == "" {
		err = fmt.Errorf("%w: the chat's process %d runs in no pane of Herdr at %s", ErrNoTerminal, b.owner.PID, b.herdr.socket)
	}
	return p, err
}

// herdrSpace is the workspace of space; "" is the project dir belongs to: the
// folder of its git checkout, else dir itself, "~" for the home folder.
func herdrSpace(space, dir string) string {
	if space != "" {
		return space
	}
	root := filepath.Clean(dir)
	for up := root; ; up = filepath.Dir(up) {
		if _, err := os.Stat(filepath.Join(up, ".git")); err == nil {
			root = up
			break
		}
		if up == filepath.Dir(up) {
			break
		}
	}
	if home, err := os.UserHomeDir(); err == nil && root == filepath.Clean(home) {
		return "~"
	}
	return filepath.Base(root)
}

// workspace finds the workspace labelled label, first in Herdr's order, or
// creates it; starting is the tab a created one begins with, "" when it existed.
func (b herdrBackend) workspace(ctx context.Context, label, dir string) (id, starting string, err error) {
	find := func() (string, error) {
		var out struct {
			Workspaces []struct {
				ID    string `json:"workspace_id"`
				Label string `json:"label"`
			} `json:"workspaces"`
		}
		if err := b.herdr.call(ctx, herdrAsk, "workspace.list", nil, &out); err != nil {
			return "", err
		}
		for _, w := range out.Workspaces {
			if w.Label == label {
				return w.ID, nil
			}
		}
		return "", nil
	}
	if id, err = find(); err != nil || id != "" {
		return id, "", err
	}
	var made struct {
		Workspace struct {
			ID string `json:"workspace_id"`
		} `json:"workspace"`
		Tab struct {
			ID string `json:"tab_id"`
		} `json:"tab"`
	}
	if err := b.herdr.call(ctx, herdrMake, "workspace.create", map[string]any{"label": label, "cwd": dir, "focus": false}, &made); err != nil {
		return "", "", err
	}
	// A concurrent spawn may have created the same one: both keep the first.
	first, err := find()
	if err != nil || (first != "" && first != made.Workspace.ID) {
		return first, "", errors.Join(err, b.drop(ctx, "workspace", made.Workspace.ID))
	}
	return made.Workspace.ID, made.Tab.ID, nil
}

// drop closes a pane, tab or workspace; one already gone is closed.
func (b herdrBackend) drop(ctx context.Context, kind, id string) error {
	err := b.herdr.call(ctx, herdrAct, kind+".close", map[string]any{kind + "_id": id}, nil)
	if refusedAs(err, kind+"_not_found") {
		return nil
	}
	return err
}

// birth runs cmd in a new tab of target (a workspace_id, or the tab_id it replaces).
func (b herdrBackend) birth(ctx context.Context, target map[string]any, cmd Command, title string) (herdrPane, error) {
	if len(cmd.Argv) == 0 {
		return herdrPane{}, errors.New("terminal: empty command")
	}
	// Herdr starts a command whose folder is missing in the home folder.
	if info, err := os.Stat(cmd.Dir); err != nil {
		return herdrPane{}, fmt.Errorf("terminal: the folder: %w", err)
	} else if !info.IsDir() {
		return herdrPane{}, fmt.Errorf("terminal: %s is not a folder", cmd.Dir)
	}
	// Herdr refuses a missing command, but the one it is given here is sh.
	if strings.Contains(cmd.Argv[0], "/") {
		if _, err := os.Stat(cmd.Argv[0]); err != nil {
			return herdrPane{}, fmt.Errorf("terminal: the command: %w", err)
		}
	}
	// The script is the birth's ticket: a request Herdr never answered may still
	// be carried out, and a tab made after its script was taken away ends at once.
	script, err := launchScript(Command{Argv: cmd.Argv})
	if err != nil {
		return herdrPane{}, err
	}
	root := map[string]any{"type": "pane", "command": []string{"/bin/sh", script}, "cwd": cmd.Dir}
	if len(cmd.Env) > 0 {
		root["env"] = cmd.Env
	}
	params := map[string]any{"focus": false, "root": root}
	if title != "" {
		params["tab_label"] = title
	}
	for k, v := range target {
		params[k] = v
	}
	var out struct {
		Layout struct {
			Root struct {
				PaneID string `json:"pane_id"`
			} `json:"root"`
		} `json:"layout"`
	}
	if err := b.herdr.call(ctx, herdrMake, "layout.apply", params, &out); err != nil {
		return herdrPane{}, errors.Join(err, removeScript(script))
	}
	p, err := b.herdr.pane(ctx, out.Layout.Root.PaneID)
	if refusedAs(err, "pane_not_found") {
		return p, fmt.Errorf("terminal: %s ended as soon as it started", cmd.Argv[0])
	}
	if err != nil {
		// Unnamed, the new window could never be driven or closed again.
		return p, errors.Join(err, b.drop(ctx, "pane", out.Layout.Root.PaneID))
	}
	return p, nil
}

func (b herdrBackend) Spawn(ctx context.Context, cmd Command, title, space string) (Ref, error) {
	if cmd.Dir == "" {
		dir, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("terminal: the folder: %w", err)
		}
		cmd.Dir = dir
	}
	if err := b.herdr.usable(ctx); err != nil {
		return "", err
	}
	id, starting, err := b.workspace(ctx, herdrSpace(space, cmd.Dir), cmd.Dir)
	if err != nil {
		return "", err
	}
	target := map[string]any{"workspace_id": id}
	if starting != "" {
		target = map[string]any{"tab_id": starting}
	}
	p, err := b.birth(ctx, target, cmd, title)
	if err != nil {
		if starting != "" {
			err = errors.Join(err, b.drop(ctx, "workspace", id))
		}
		return "", err
	}
	return b.ref(p), nil
}

// Respawn starts cmd in a tab of its own, held at respawnGate, moves it beside
// the old pane, then closes that one: Herdr has no call that replaces a
// pane's process, and one that replaces the tab would end the panes beside it.
func (b herdrBackend) Respawn(ctx context.Context, ref Ref, cmd Command) (Ref, error) {
	if len(cmd.Argv) == 0 {
		return "", errors.New("terminal: empty command")
	}
	old, err := b.pane(ctx, ref)
	if err != nil {
		return "", err
	}
	root, err := b.herdr.root(ctx, old.PaneID)
	if err != nil {
		return "", err
	}
	replaced := []proc.Process{{PID: root}}
	if replaced[0].Start, err = proc.Start(root); err != nil {
		return "", fmt.Errorf("terminal: the process of %s: %w", ref, err)
	}
	if b.owner.PID != 0 && b.owner.PID != root {
		replaced = append(replaced, b.owner)
	}
	if cmd.Dir == "" {
		cmd.Dir = old.Cwd
	}
	p, err := b.birth(ctx, map[string]any{"workspace_id": old.WorkspaceID}, gated(cmd, replaced), "")
	if err != nil {
		return "", err
	}
	var moved struct {
		Result struct {
			Pane herdrPane `json:"pane"`
		} `json:"move_result"`
	}
	err = b.herdr.call(ctx, herdrAct, "pane.move", map[string]any{"pane_id": p.PaneID, "focus": false,
		"destination": map[string]any{"type": "tab", "tab_id": old.TabID, "target_pane_id": old.PaneID, "split": "right"}}, &moved)
	if err == nil {
		// The move changes the pane's id alone: the terminal id lives with the process.
		p.PaneID = moved.Result.Pane.PaneID
		// The gate leaves at once when the command does not exist: the old process then stays.
		if _, err = b.herdr.root(ctx, p.PaneID); err != nil {
			err = fmt.Errorf("terminal: %s did not start, the chat was left as it was: %w", cmd.Argv[0], err)
		}
	}
	if err != nil {
		return "", errors.Join(err, b.drop(ctx, "pane", p.PaneID))
	}
	closed := b.drop(ctx, "pane", old.PaneID)
	if closed != nil && !silent(closed) {
		return "", errors.Join(closed, b.drop(ctx, "pane", p.PaneID))
	}
	for _, o := range replaced {
		if proc.WaitGone(ctx, o.PID, o.Start, respawnGrace) {
			continue
		}
		if closed != nil {
			// The close may still come. The new process waits for it at its gate, then runs or leaves on its own.
			return "", closed
		}
		if err := proc.Signal(o.PID, o.Start, syscall.SIGKILL); err != nil && !errors.Is(err, proc.ErrNoProcess) {
			return "", fmt.Errorf("terminal: the replaced process still runs: %w", err)
		}
	}
	return b.ref(p), nil
}

func (b herdrBackend) Capture(ctx context.Context, ref Ref, tail int) (string, error) {
	params := map[string]any{"source": "recent_unwrapped", "lines": herdrScrollback}
	if tail == Visible {
		params = map[string]any{"source": "visible"}
	} else if tail < 0 {
		return "", fmt.Errorf("terminal: negative tail %d", tail)
	}
	p, err := b.pane(ctx, ref)
	if err != nil {
		return "", err
	}
	var out struct {
		Read struct {
			Text string `json:"text"`
		} `json:"read"`
	}
	params["pane_id"] = p.PaneID
	if err := b.herdr.call(ctx, herdrRead, "pane.read", params, &out); err != nil {
		return "", err
	}
	return lastLines(out.Read.Text, tail), nil
}

func (b herdrBackend) Keys(ctx context.Context, ref Ref, keys []string, literal bool, pause time.Duration) error {
	p, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	return each(ctx, keys, pause, func(key string) error {
		name, text := "", key
		if !literal {
			name, text = herdrKey(key)
		}
		if name != "" {
			return b.herdr.call(ctx, herdrAct, "pane.send_keys", map[string]any{"pane_id": p.PaneID, "keys": []string{name}}, nil)
		}
		return b.herdr.call(ctx, herdrAct, "pane.send_text", map[string]any{"pane_id": p.PaneID, "text": text}, nil)
	})
}

// Prompt is one call, text and Enter together, so Herdr does all of it once or
// none of it; it pastes the text itself when the program asked for pastes.
func (b herdrBackend) Prompt(ctx context.Context, ref Ref, text string) error {
	text = promptText(text)
	if strings.TrimSpace(text) == "" {
		return errors.New("terminal: empty prompt")
	}
	p, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	err = b.herdr.call(ctx, herdrAct, "pane.send_input", map[string]any{"pane_id": p.PaneID, "text": text, "keys": []string{"Enter"}}, nil)
	if silent(err) {
		return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	return err
}

// Show focuses the pane for a caller in the same Herdr; any other terminal
// attaches to it, without the caller's own Herdr variables, which would make
// Herdr refuse to run inside itself.
func (b herdrBackend) Show(ctx context.Context, ref Ref, caller Ref) ([]string, error) {
	p, err := b.pane(ctx, ref)
	if err != nil {
		return nil, err
	}
	if socket, _, ok := splitHerdrRef(caller); ok && socket == b.herdr.socket {
		return nil, b.herdr.call(ctx, herdrAct, "pane.focus", map[string]any{"pane_id": p.PaneID}, nil)
	}
	return []string{"env", "-u", "HERDR_ENV", "-u", "HERDR_PANE_ID", "-u", "HERDR_TAB_ID", "-u", "HERDR_WORKSPACE_ID",
		"HERDR_SOCKET_PATH=" + b.herdr.socket, herdrBin, "terminal", "attach", p.TerminalID}, nil
}

func (b herdrBackend) Place(ctx context.Context, ref Ref, space string) error {
	p, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	var tab struct {
		Tab struct {
			Label string `json:"label"`
		} `json:"tab"`
	}
	if err := b.herdr.call(ctx, herdrAsk, "tab.get", map[string]any{"tab_id": p.TabID}, &tab); err != nil {
		return err
	}
	id, starting, err := b.workspace(ctx, herdrSpace(space, p.Cwd), p.Cwd)
	if err != nil || id == p.WorkspaceID {
		return err
	}
	err = b.herdr.call(ctx, herdrAct, "pane.move", map[string]any{"pane_id": p.PaneID, "focus": false,
		"destination": map[string]any{"type": "new_tab", "workspace_id": id, "label": tab.Tab.Label}}, nil)
	if starting != "" && !silent(err) {
		// Closed whether the move worked or not: a failed one leaves the new workspace empty, and it closes with its tab.
		err = errors.Join(err, b.drop(ctx, "tab", starting))
	}
	return err
}

func (b herdrBackend) Rename(ctx context.Context, ref Ref, title string) error {
	p, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	all, err := b.herdr.panes(ctx)
	if err != nil {
		return err
	}
	for _, other := range all {
		if other.TabID == p.TabID && other.TerminalID != p.TerminalID {
			return ErrSharedWindow
		}
	}
	return b.herdr.call(ctx, herdrAct, "tab.rename", map[string]any{"tab_id": p.TabID, "label": title}, nil)
}

func (b herdrBackend) Close(ctx context.Context, ref Ref) error {
	p, err := b.pane(ctx, ref)
	if err != nil {
		return err
	}
	return b.drop(ctx, "pane", p.PaneID)
}

// Alive is false for a terminal that is gone, a server that is gone included.
func (b herdrBackend) Alive(ctx context.Context, ref Ref) (bool, error) {
	_, err := b.pane(ctx, ref)
	if errors.Is(err, ErrNoTerminal) || errors.Is(err, errHerdrDown) {
		return false, nil
	}
	return err == nil, err
}

// gated is cmd behind respawnGate until every replaced process is gone.
func gated(cmd Command, replaced []proc.Process) Command {
	var pids []string
	for _, p := range replaced {
		pids = append(pids, strconv.Itoa(p.PID))
	}
	cmd.Argv = append([]string{"sh", "-c", respawnGate, "sh", strings.Join(pids, " ")}, cmd.Argv...)
	return cmd
}
