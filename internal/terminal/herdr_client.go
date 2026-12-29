package terminal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	herdrBin = "herdr"
	// herdrProtocol is the oldest socket protocol with every call this package makes.
	herdrProtocol = 22
	// herdrRequestMax is Herdr's own cap on one request line; herdrAnswerMax
	// bounds an answer: a pane.read of 1000 wide lines passes 1 MiB.
	herdrRequestMax = 1 << 20
	herdrAnswerMax  = 16 << 20
)

// How long one exchange may take; tests shorten them. A wake must end well
// inside registry.ClaimLease, or its message is claimed a second time.
var (
	herdrDial = 500 * time.Millisecond
	herdrAsk  = 2 * time.Second  // a question
	herdrAct  = 5 * time.Second  // a call that changes something
	herdrMake = 2 * time.Minute  // a new workspace or tab: a loaded Herdr takes its time, and giving up early fails a start
	herdrRead = 21 * time.Second // Herdr's own limit on reading scrollback
)

// errHerdrDown is a Herdr that is not running, or not installed.
var errHerdrDown = errors.New("herdr is not running")

// errNoRoot is a pane whose process Herdr does not name.
var errNoRoot = errors.New("names no process")

// herdrRefusal is Herdr's own answer that it did not do what was asked.
type herdrRefusal struct{ Code, Message string }

func (e *herdrRefusal) Error() string { return e.Message + " (" + e.Code + ")" }

func refusedAs(err error, code string) bool {
	var r *herdrRefusal
	return errors.As(err, &r) && r.Code == code
}

// herdrSilence is a request Herdr was handed whole and never answered: it
// carries it out exactly once when it gets to it, so it may still happen.
type herdrSilence struct{ why error }

func (e *herdrSilence) Error() string {
	return "no answer, it may still be carried out: " + e.why.Error()
}
func (e *herdrSilence) Unwrap() error { return e.why }

func silent(err error) bool {
	var s *herdrSilence
	return errors.As(err, &s)
}

// herdrClient talks to one Herdr server: a connection per request, one JSON line each way.
type herdrClient struct{ socket string }

// call makes one request and decodes its result into result (nil: ignored).
// A *herdrSilence may still be carried out; every other error means it was not.
func (h herdrClient) call(ctx context.Context, limit time.Duration, method string, params map[string]any, result any) error {
	if err := h.exchange(ctx, limit, method, params, result); err != nil {
		return fmt.Errorf("herdr %s at %s: %w", method, h.socket, err)
	}
	return nil
}

func (h herdrClient) exchange(ctx context.Context, limit time.Duration, method string, params map[string]any, result any) error {
	if params == nil {
		params = map[string]any{}
	}
	line, err := json.Marshal(map[string]any{"id": "crosschat", "method": method, "params": params})
	if err != nil {
		return err
	}
	if len(line) >= herdrRequestMax {
		return fmt.Errorf("the request is %d bytes, Herdr takes fewer than %d", len(line), herdrRequestMax)
	}
	conn, err := (&net.Dialer{Timeout: herdrDial}).DialContext(ctx, "unix", h.socket)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		if _, lerr := exec.LookPath(herdrBin); lerr != nil {
			return fmt.Errorf("%w, and no herdr command is on PATH", errHerdrDown)
		}
		return errHerdrDown
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(limit)); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })()
	// Herdr drops a line that ends before its newline, so a write cut short did nothing.
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return err
	}
	raw, err := bufio.NewReader(io.LimitReader(conn, herdrAnswerMax)).ReadBytes('\n')
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			err = fmt.Errorf("no answer within %s", limit)
		}
		return &herdrSilence{errors.Join(err, ctx.Err())}
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *herdrRefusal   `json:"error"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return &herdrSilence{fmt.Errorf("malformed answer: %w", err)}
	}
	if answer.Error != nil {
		return answer.Error
	}
	if len(answer.Result) == 0 {
		return &herdrSilence{errors.New("malformed answer: neither result nor error")}
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(answer.Result, result); err != nil {
		return &herdrSilence{fmt.Errorf("malformed result: %w", err)}
	}
	return nil
}

// usable is nil when the server runs and speaks a protocol this package knows.
func (h herdrClient) usable(ctx context.Context) error {
	var pong struct {
		Version  string `json:"version"`
		Protocol int    `json:"protocol"`
	}
	if err := h.call(ctx, herdrAsk, "ping", nil, &pong); err != nil {
		return err
	}
	if pong.Protocol < herdrProtocol {
		return fmt.Errorf("herdr at %s is too old: version %s speaks protocol %d, crosschat needs %d; update Herdr and restart its server", h.socket, dashed(pong.Version), pong.Protocol, herdrProtocol)
	}
	return nil
}

func dashed(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// herdrSocket is the server Herdr's own command would reach from this environment.
func herdrSocket(getenv func(string) string) (string, error) {
	if socket := getenv("HERDR_SOCKET_PATH"); socket != "" {
		return socket, nil
	}
	config := getenv("XDG_CONFIG_HOME")
	if config == "" {
		home := getenv("HOME")
		if home == "" {
			return "", errors.New("herdr socket: none of HERDR_SOCKET_PATH, XDG_CONFIG_HOME and HOME is set")
		}
		config = filepath.Join(home, ".config")
	}
	dir := filepath.Join(config, "herdr")
	if session := getenv("HERDR_SESSION"); session != "" && session != "default" {
		if strings.ContainsAny(session, "/\\") || session == ".." {
			return "", fmt.Errorf("herdr socket: HERDR_SESSION %q is not a session name", session)
		}
		dir = filepath.Join(dir, "sessions", session)
	}
	return filepath.Join(dir, "herdr.sock"), nil
}

// herdrPane is where a terminal shows now; Herdr changes a pane's id when it moves.
type herdrPane struct {
	PaneID      string `json:"pane_id"`
	TerminalID  string `json:"terminal_id"`
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	Cwd         string `json:"cwd"`
}

func (h herdrClient) panes(ctx context.Context) ([]herdrPane, error) {
	var out struct {
		Panes []herdrPane `json:"panes"`
	}
	return out.Panes, h.call(ctx, herdrAsk, "pane.list", nil, &out)
}

func (h herdrClient) pane(ctx context.Context, paneID string) (herdrPane, error) {
	var out struct {
		Pane herdrPane `json:"pane"`
	}
	err := h.call(ctx, herdrAsk, "pane.get", map[string]any{"pane_id": paneID}, &out)
	if err == nil && (out.Pane.PaneID == "" || !strings.HasPrefix(out.Pane.TerminalID, herdrTerminal)) {
		err = fmt.Errorf("herdr pane.get at %s: pane %s came back as pane %q of terminal %q", h.socket, paneID, out.Pane.PaneID, out.Pane.TerminalID)
	}
	return out.Pane, err
}

// root is the process the pane was started with.
func (h herdrClient) root(ctx context.Context, paneID string) (int, error) {
	var out struct {
		Info struct {
			ShellPID int `json:"shell_pid"`
		} `json:"process_info"`
	}
	if err := h.call(ctx, herdrAsk, "pane.process_info", map[string]any{"pane_id": paneID}, &out); err != nil {
		return 0, err
	}
	if out.Info.ShellPID <= 1 {
		return 0, fmt.Errorf("herdr pane.process_info at %s: pane %s %w", h.socket, paneID, errNoRoot)
	}
	return out.Info.ShellPID, nil
}

// holding is the pane started with one of pids, a zero pane when none is. A
// pane that closes meanwhile is passed over; one that names no process is too,
// its error returned only when no other pane holds them; any other failure
// ends the search: "could not look" is never "not there".
func (h herdrClient) holding(ctx context.Context, panes []herdrPane, pids map[int]bool) (herdrPane, error) {
	var blind error
	for _, p := range panes {
		root, err := h.root(ctx, p.PaneID)
		if refusedAs(err, "pane_not_found") {
			continue
		}
		if errors.Is(err, errNoRoot) {
			blind = err
			continue
		}
		if err != nil {
			return herdrPane{}, err
		}
		if pids[root] {
			return p, nil
		}
	}
	return herdrPane{}, blind
}
