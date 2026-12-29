package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// Bounds of one exchange with a Codex app server; tests shorten codexReplyWait.
var (
	codexDialWait  = 3 * time.Second
	codexReplyWait = 10 * time.Second
)

// codexRefusal is a request a Codex app server answered with an error: it did nothing.
type codexRefusal struct{ method, message string }

func (e *codexRefusal) Error() string { return e.method + ": " + e.message }

// codexServer is one connection to a Codex app server: JSON-RPC in websocket
// text frames over its unix socket, what `codex --remote` itself speaks.
type codexServer struct {
	conn *websocket.Conn
	last int
}

// codexDial opens a connection to the app server listening on socket.
func codexDial(ctx context.Context, socket string) (*codexServer, error) {
	ctx, cancel := context.WithTimeout(ctx, codexDialWait)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}}
	conn, _, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return nil, fmt.Errorf("codex app server at %s: %w", socket, err)
	}
	conn.SetReadLimit(-1) // a thread's turns have no bound
	s := &codexServer{conn: conn}
	// experimentalApi: turn/start on a thread this connection has not resumed, thread/settings/update.
	hello := map[string]any{"clientInfo": map[string]string{"name": "crosschat", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}}
	if err = s.call(ctx, "initialize", hello, nil); err == nil {
		err = conn.Write(ctx, websocket.MessageText, []byte(`{"method":"initialized"}`))
	}
	if err != nil {
		s.close()
		return nil, fmt.Errorf("codex app server at %s: %w", socket, err)
	}
	return s, nil
}

func (s *codexServer) close() { s.conn.CloseNow() }

// call sends one request and decodes its answer into result (nil: dropped). A
// *codexRefusal is the server's own no; terminal.ErrUnconfirmed is a request
// that went out and got no answer, so it may have been done.
func (s *codexServer) call(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, codexReplyWait)
	defer cancel()
	s.last++
	raw, err := json.Marshal(map[string]any{"id": s.last, "method": method, "params": params})
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if err := s.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		return fmt.Errorf("%s: %w", method, err) // the request never went out
	}
	for {
		_, raw, err := s.conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w: %w", method, terminal.ErrUnconfirmed, err)
		}
		var answer struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			return fmt.Errorf("%s: %w: %w", method, terminal.ErrUnconfirmed, err)
		}
		if answer.Method != "" || string(answer.ID) != fmt.Sprint(s.last) { // the server's own notification or question
			continue
		}
		if answer.Error != nil {
			return &codexRefusal{method, answer.Error.Message}
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(answer.Result, result); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		return nil
	}
}

// codexListen is the unix socket a codex app server's command line names, "" for none.
func codexListen(args []string) string {
	for i, a := range args {
		if a == "--listen" && i+1 < len(args) {
			a = "--listen=" + args[i+1]
		}
		if path, ok := strings.CutPrefix(a, "--listen=unix://"); ok {
			return path
		}
	}
	return ""
}

// codexOwnPrefix opens the socket name of a server crosschat started for one
// chat's screen (codexscreen.go).
const codexOwnPrefix = "crosschat-"

// codexOwnServer reports whether args are such a server's: the process of one
// chat, unlike Codex's background server.
func codexOwnServer(args []string) bool {
	return slices.Contains(args, "app-server") && strings.HasPrefix(filepath.Base(codexListen(args)), codexOwnPrefix)
}

// codexSharedSocket is where Codex's own background server of a home listens.
func codexSharedSocket(home string) string {
	return filepath.Join(home, "app-server-control", "app-server-control.sock")
}

// codexSocket is the app server that runs c's thread: the one c's own process
// is, else its home's background server; "" when there is none, as for a
// screen started with --no-daemon, whose threads no other process reaches (its
// thread/resume and `codex queue` refuse them, run live).
func codexSocket(c registry.Chat) string {
	if c.HostPID != 0 {
		args := argsOf(c.HostPID, c.HostStart)
		if codexOwnServer(args) {
			return codexListen(args)
		}
		if slices.Contains(args, "--no-daemon") {
			return ""
		}
	}
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	socket := codexSharedSocket(home)
	if _, err := os.Stat(socket); err != nil {
		return ""
	}
	return socket
}

// codexThread is what an app server says of a loaded thread.
type codexThread struct {
	ID        string `json:"id"`
	Cwd       string `json:"cwd"`
	CreatedAt int64  `json:"createdAt"` // Unix seconds
	Parent    string `json:"parentThreadId"`
	Path      string `json:"path"`
}

// threads are the loaded threads a person's screen can show: no sub-agent's.
func (s *codexServer) threads(ctx context.Context) ([]codexThread, error) {
	var loaded struct {
		Data []string `json:"data"`
	}
	if err := s.call(ctx, "thread/loaded/list", struct{}{}, &loaded); err != nil {
		return nil, err
	}
	var out []codexThread
	for _, id := range loaded.Data {
		var read struct {
			Thread codexThread `json:"thread"`
		}
		err := s.call(ctx, "thread/read", map[string]string{"threadId": id}, &read)
		if refused := new(codexRefusal); errors.As(err, &refused) {
			continue // unloaded meanwhile
		}
		if err != nil {
			return nil, err
		}
		if read.Thread.Parent == "" {
			out = append(out, read.Thread)
		}
	}
	return out, nil
}

// codexNative runs act on c's thread over the app server that runs it. An
// *ErrNoRoute is a server that is not there, or that answered no: nothing was
// done, so the caller may take another route.
func codexNative(ctx context.Context, c registry.Chat, what string, act func(s *codexServer, thread string) error) error {
	noRoute := func(why string) error { return &ErrNoRoute{Engine: "codex", What: what, Why: why} }
	socket := codexSocket(c)
	if socket == "" {
		return noRoute("no app server runs its thread")
	}
	s, err := codexDial(ctx, socket)
	if err != nil {
		return noRoute(err.Error())
	}
	defer s.close()
	thread := c.SessionID
	if c.Pending() { // Codex tells a thread to no hook before its first prompt; the server knows it
		if c.HostPID == 0 || !codexOwnServer(argsOf(c.HostPID, c.HostStart)) {
			return noRoute("its thread is not known yet")
		}
		threads, err := s.threads(ctx)
		if err != nil {
			return noRoute(err.Error())
		}
		if len(threads) != 1 {
			return noRoute(fmt.Sprintf("its server holds %d threads", len(threads)))
		}
		thread = threads[0].ID
	}
	err = act(s, thread)
	if refused := new(codexRefusal); errors.As(err, &refused) {
		return noRoute(err.Error())
	}
	if err != nil {
		return fmt.Errorf("codex %s of chat %s: %w", what, c.ChatID, err)
	}
	return nil
}

// codexSend gives c's thread text as its person's prompt: it starts a turn,
// the first one and one after an interrupt too, and joins a running one.
func codexSend(ctx context.Context, c registry.Chat, text string) error {
	return codexNative(ctx, c, "message", func(s *codexServer, thread string) error {
		return s.call(ctx, "turn/start", map[string]any{
			"threadId": thread, "clientUserMessageId": uuid.NewString(),
			"input": []map[string]string{{"type": "text", "text": text}},
		}, nil)
	})
}

func codexInterrupt(ctx context.Context, c registry.Chat) error {
	return codexNative(ctx, c, "interrupt", func(s *codexServer, thread string) error {
		var turns struct {
			Data []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"data"`
		}
		if err := s.call(ctx, "thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "itemsView": "notLoaded"}, &turns); err != nil {
			return err
		}
		if len(turns.Data) == 0 || turns.Data[0].Status != "inProgress" {
			return &codexRefusal{"thread/turns/list", "no running turn"}
		}
		return s.call(ctx, "turn/interrupt", map[string]string{"threadId": thread, "turnId": turns.Data[0].ID}, nil)
	})
}

func codexRename(ctx context.Context, c registry.Chat, name string) error {
	return codexNative(ctx, c, "rename", func(s *codexServer, thread string) error {
		return s.call(ctx, "thread/name/set", map[string]string{"threadId": thread, "name": name}, nil)
	})
}

func codexRetune(ctx context.Context, c registry.Chat, model, effort string) error {
	return codexNative(ctx, c, "retune", func(s *codexServer, thread string) error {
		params := map[string]string{"threadId": thread}
		if model != "" {
			params["model"] = model
		}
		if effort != "" {
			params["effort"] = effort
		}
		return s.call(ctx, "thread/settings/update", params, nil)
	})
}

// codexCommand runs a slash command by the request that does the same: to an
// app server "/x" is plain text for the model, so a command with no request of
// its own has no route and is typed.
func codexCommand(ctx context.Context, c registry.Chat, command string) error {
	words := strings.Fields(command)
	switch {
	case len(words) == 1 && words[0] == "/compact":
		return codexNative(ctx, c, "compact", func(s *codexServer, thread string) error {
			return s.call(ctx, "thread/compact/start", map[string]string{"threadId": thread}, nil)
		})
	case len(words) > 1 && words[0] == "/rename":
		return codexRename(ctx, c, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(command), "/rename")))
	case len(words) == 2 && words[0] == "/model":
		return codexRetune(ctx, c, words[1], "")
	case len(words) == 3 && words[0] == "/model":
		return codexRetune(ctx, c, words[1], words[2])
	}
	return &ErrNoRoute{Engine: "codex", What: "run " + command, Why: "its app server has no request for this command"}
}

// codexFresh is the one thread of home's background server that began in dir
// since began and has had no prompt: what a screen of that server shows before
// its first. "" when there is none or more than one.
func codexFresh(home, dir string, began time.Time) (string, error) {
	socket := codexSharedSocket(home)
	if _, err := os.Stat(socket); err != nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), codexDialWait)
	defer cancel()
	s, err := codexDial(ctx, socket)
	if err != nil {
		return "", err
	}
	defer s.close()
	threads, err := s.threads(ctx)
	if err != nil {
		return "", err
	}
	var fresh []string
	for _, t := range threads {
		if _, err := os.Stat(t.Path); t.Cwd == dir && t.CreatedAt >= began.Unix() && t.Path != "" && os.IsNotExist(err) {
			fresh = append(fresh, t.ID)
		}
	}
	if len(fresh) != 1 {
		return "", nil
	}
	return fresh[0], nil
}
