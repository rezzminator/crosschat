package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Codex is the Codex adapter: one thread at a time per process, named in
// {home}/session_index.jsonl, woken by `codex queue`.
type Codex struct{}

const (
	// codexIndexTail is how much of the session index Refresh reads from its end.
	codexIndexTail = 64 << 10
)

// codexQueueTimeout bounds one `codex queue` run; tests shorten it.
var codexQueueTimeout = 15 * time.Second

// executableOf is the program path of a pid; tests replace it.
var executableOf = proc.Executable

func (Codex) Name() string { return "codex" }

// Home is $CODEX_HOME, else $HOME/.codex.
func (Codex) Home() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	return filepath.Join(os.Getenv("HOME"), ".codex")
}

// Host is the nearest ancestor whose executable's base name is codex; with
// none, the direct parent (the process that runs hooks and MCP children).
func (Codex) Host(ancestors []proc.Process, _ string) (proc.Process, error) {
	for _, p := range ancestors {
		if len(p.Args) > 0 && filepath.Base(p.Args[0]) == "codex" {
			return p, nil
		}
		if exe, err := executableOf(p.PID); err == nil && filepath.Base(exe) == "codex" {
			return p, nil
		}
	}
	if len(ancestors) == 0 {
		return proc.Process{}, errors.New("codex host: this process has no parent")
	}
	return ancestors[0], nil
}

// CodexName is the thread_name of the last line of the session index in
// home whose id is session, read from the last 64 KiB; "" when it has none.
func CodexName(home, session string) (string, error) {
	f, err := os.Open(filepath.Join(home, "session_index.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read codex session index: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("read codex session index: %w", err)
	}
	offset := max(info.Size()-codexIndexTail, 0)
	tail, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return "", fmt.Errorf("read codex session index: %w", err)
	}
	lines := bytes.Split(tail, []byte("\n"))
	if offset > 0 {
		lines = lines[1:] // the first line is cut by the window
	}
	for i := len(lines) - 1; i >= 0; i-- {
		var line struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if json.Unmarshal(lines[i], &line) == nil && line.ID == session {
			return line.ThreadName, nil
		}
	}
	return "", nil
}

// Resumed is the thread of `codex … resume THREAD`: Codex fires no hook for
// a resumed thread until its first prompt, so mail queued for it would wait
// for the user without this. `resume --last` and the picker name no thread.
func (Codex) Resumed(host proc.Process) string {
	for i, a := range host.Args {
		if a != "resume" {
			continue
		}
		for _, b := range host.Args[i+1:] {
			if _, err := uuid.Parse(b); err == nil {
				return b
			}
		}
	}
	return ""
}

// Refresh reads the thread's name from the session index; Codex does not say
// who named it, so the source is engine. State comes from the hooks.
func (Codex) Refresh(ctx context.Context, c registry.Chat) (registry.Event, error) {
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	name, err := CodexName(home, c.SessionID)
	if err != nil {
		return registry.Event{}, fmt.Errorf("codex refresh of chat %s: %w", c.ChatID, err)
	}
	if name == "" || (name == c.Name && c.NameSource == "engine") {
		return registry.Event{}, nil
	}
	return registry.Event{Kind: registry.Refresh, Engine: "codex", SessionID: c.SessionID, HostPID: c.HostPID, HostStart: c.HostStart, Home: home, Name: name, NameSource: "engine"}, nil
}

// Wake queues text onto the thread: the host's own `codex queue`, run with
// the chat's home. Exit 0 is the delivery; Codex starts the turn itself 5 to
// 10 s later. It must run in the receiver's MCP child, outside the session's sandbox.
func (Codex) Wake(ctx context.Context, c registry.Chat, text string) error {
	exe, err := executableOf(c.HostPID)
	if err != nil {
		return fmt.Errorf("codex wake of chat %s: %w", c.ChatID, err)
	}
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	ctx, cancel := context.WithTimeout(ctx, codexQueueTimeout)
	defer cancel()
	var stderr bytes.Buffer
	// --flag=value: a body starting with '-' must never parse as a flag.
	cmd := exec.CommandContext(ctx, exe, "queue", "--thread="+c.SessionID, "--message="+text)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("codex wake of chat %s: %s queue: %w: %s", c.ChatID, exe, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Caller is the chat of the thread id in the tool call's _meta. A thread the
// registry has never seen (crosschat loaded mid-session, or a /new) is
// recorded through the door as a Refresh with the host's facts.
func (Codex) Caller(ctx context.Context, reg *registry.Registry, host proc.Process, meta map[string]any, args map[string]any) (*registry.Chat, error) {
	thread, _ := meta["threadId"].(string)
	if thread == "" {
		return nil, errors.New("codex caller: the tool call's _meta has no threadId")
	}
	c, found, err := reg.BySession(ctx, "codex", thread)
	if err != nil {
		return nil, err
	}
	if found {
		return &c, nil
	}
	home := Codex{}.Home()
	name, err := CodexName(home, thread)
	if err != nil {
		return nil, fmt.Errorf("codex caller: %w", err)
	}
	e := registry.Event{Kind: registry.Refresh, Engine: "codex", SessionID: thread, Home: home, HostPID: host.PID, HostStart: host.Start}
	if name != "" {
		e.Name, e.NameSource = name, "engine"
	}
	c, err = reg.Record(ctx, e)
	if err != nil {
		return nil, err
	}
	return &c, nil
}
