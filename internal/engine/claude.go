package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Claude is Claude Code: one session per process, each running process
// listed in {home}/sessions/{pid}.json, woken through its messaging socket.
type Claude struct{}

// ClaudeSession is one {home}/sessions/{pid}.json file.
type ClaudeSession struct {
	SessionID           string `json:"sessionId"`
	Name                string `json:"name"`
	NameSource          string `json:"nameSource"` // derived | auto | user
	Status              string `json:"status"`     // idle | busy
	MessagingSocketPath string `json:"messagingSocketPath"`
}

// wakeTimeout bounds one socket write.
const wakeTimeout = 5 * time.Second

// wakeLinger is how long Wake keeps the connection open after its frame.
const wakeLinger = 2 * time.Second

func (Claude) Name() string { return "claude" }

// Home is $CLAUDE_CONFIG_DIR, else $HOME/.claude.
func (Claude) Home() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(os.Getenv("HOME"), ".claude")
}

func claudeSessionPath(home string, pid int) string {
	return filepath.Join(home, "sessions", strconv.Itoa(pid)+".json")
}

// ReadClaudeSession reads the sessions file of the Claude Code process pid.
func ReadClaudeSession(home string, pid int) (ClaudeSession, error) {
	raw, err := os.ReadFile(claudeSessionPath(home, pid))
	if err != nil {
		return ClaudeSession{}, err
	}
	var s ClaudeSession
	if err := json.Unmarshal(raw, &s); err != nil {
		return ClaudeSession{}, fmt.Errorf("read %s: %w", claudeSessionPath(home, pid), err)
	}
	return s, nil
}

// ClaudeName maps a sessions file's name to an event's name and source; a
// derived name is not taken.
func ClaudeName(s ClaudeSession) (name, source string) {
	switch s.NameSource {
	case "user":
		return s.Name, "user"
	case "auto":
		return s.Name, "auto"
	}
	return "", ""
}

// Host is the nearest ancestor with a sessions file; with none, the direct
// parent (the process that runs hooks and MCP children).
func (Claude) Host(ancestors []proc.Process, home string) (proc.Process, error) {
	for _, p := range ancestors {
		if _, err := os.Stat(claudeSessionPath(home, p.PID)); err == nil {
			return p, nil
		}
	}
	if len(ancestors) == 0 {
		return proc.Process{}, errors.New("claude host: this process has no parent")
	}
	return ancestors[0], nil
}

// Refresh reads the host's sessions file: status, a user or auto name, the
// socket; a different session id there is a /clear the hooks did not report,
// recorded as a Start with source clear. A missing file changes nothing.
func (Claude) Refresh(ctx context.Context, c registry.Chat) (registry.Event, error) {
	home := c.Home
	if home == "" {
		home = Claude{}.Home()
	}
	s, err := ReadClaudeSession(home, c.HostPID)
	if errors.Is(err, fs.ErrNotExist) {
		return registry.Event{}, nil
	}
	if err != nil {
		return registry.Event{}, fmt.Errorf("claude refresh of chat %s: %w", c.ChatID, err)
	}
	name, source := ClaudeName(s)
	e := registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: c.SessionID, HostPID: c.HostPID, HostStart: c.HostStart, Home: home, Wake: s.MessagingSocketPath}
	if name != "" && (name != c.Name || source != c.NameSource) {
		e.Name, e.NameSource = name, source
	}
	if s.Status == registry.StateIdle || s.Status == registry.StateBusy {
		e.State = s.Status
	}
	if s.SessionID != "" && s.SessionID != c.SessionID {
		e.Kind, e.SessionID, e.Source, e.State = registry.Start, s.SessionID, "clear", ""
		return e, nil
	}
	if e.Name == "" && (e.State == "" || e.State == c.State) && (e.Wake == "" || e.Wake == c.Wake) {
		return registry.Event{}, nil
	}
	return e, nil
}

// Wake writes one user frame to the chat's messaging socket (fallback: this
// process's CLAUDE_CODE_MESSAGING_SOCKET). The socket never answers: a
// complete write is the delivery. It must run in the receiver's own MCP
// child; a frame from another process waits behind a dialog.
func (Claude) Wake(ctx context.Context, c registry.Chat, text string) error {
	socket := c.Wake
	if socket == "" {
		socket = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET")
	}
	if socket == "" {
		return fmt.Errorf("claude wake of chat %s: no messaging socket recorded", c.ChatID)
	}
	frame, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	if err != nil {
		return fmt.Errorf("claude wake of chat %s: %w", c.ChatID, err)
	}
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return fmt.Errorf("claude wake of chat %s: %w", c.ChatID, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetWriteDeadline(deadline); err != nil {
			return fmt.Errorf("claude wake of chat %s: %w", c.ChatID, err)
		}
	}
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		return fmt.Errorf("claude wake of chat %s: write %s: %w", c.ChatID, socket, err)
	}
	// Claude Code verifies the sender's pid on the open connection; a frame
	// whose sender already hung up arrives "from an unidentified session" and
	// a bypass-mode receiver holds it behind a dialog. Stay connected until
	// Claude Code closes or wakeLinger passes; it never sends a byte.
	if err := conn.SetReadDeadline(time.Now().Add(wakeLinger)); err != nil {
		return fmt.Errorf("claude wake of chat %s: %w", c.ChatID, err)
	}
	_, _ = io.Copy(io.Discard, conn) // ends on EOF or the deadline; neither is a delivery failure
	return nil
}

// Caller is the one running claude chat hosted by host (the MCP child's
// parent). A host the registry holds no chat for (crosschat loaded mid-
// session) is adopted from its sessions file through the recording door.
func (Claude) Caller(ctx context.Context, reg *registry.Registry, host proc.Process, meta map[string]any, args map[string]any) (*registry.Chat, error) {
	chats, err := reg.OnHost(ctx, "claude", host.PID, host.Start)
	if err != nil {
		return nil, err
	}
	switch len(chats) {
	case 1:
		return &chats[0], nil
	case 0:
	default:
		ids := make([]string, len(chats))
		for i, c := range chats {
			ids[i] = c.ChatID
		}
		return nil, fmt.Errorf("claude caller: %d running chats on process %d (%s)", len(chats), host.PID, strings.Join(ids, ", "))
	}
	home := Claude{}.Home()
	s, err := ReadClaudeSession(home, host.PID)
	if err != nil {
		return nil, fmt.Errorf("claude caller: no chat recorded for process %d and its sessions file is unreadable: %w", host.PID, err)
	}
	if s.SessionID == "" {
		return nil, fmt.Errorf("claude caller: the sessions file of process %d names no session", host.PID)
	}
	name, source := ClaudeName(s)
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: s.SessionID, Home: home, HostPID: host.PID, HostStart: host.Start, Wake: s.MessagingSocketPath, Name: name, NameSource: source})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// RunningSessions lists the session ids of every live Claude Code process
// with a sessions file under home.
func (Claude) RunningSessions(home string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(home, "sessions"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list claude sessions: %w", err)
	}
	var out []string
	for _, entry := range entries {
		pid, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil || !strings.HasSuffix(entry.Name(), ".json") || !proc.Alive(pid, "") {
			continue
		}
		s, err := ReadClaudeSession(home, pid)
		if err != nil || s.SessionID == "" {
			continue
		}
		out = append(out, s.SessionID)
	}
	return out, nil
}
