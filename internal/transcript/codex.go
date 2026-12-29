package transcript

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/rezzminator/crosschat/internal/registry"
)

// codexReader reads Codex rollouts: {home}/sessions/Y/M/D/rollout-{time}-{thread}.jsonl,
// moved to archived_sessions when archived.
// shortcut: a rollout Codex compressed (.jsonl.zst) is not read, since no zstd decoder is
// in the dependencies; upgrade when a store holds them.
type codexReader struct{}

var rolloutName = regexp.MustCompile(`^rollout-.*?([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl$`)

func isRollout(name string) bool { return rolloutName.MatchString(name) }

// threadOf is the thread id a rollout's file name carries.
func threadOf(path string) string {
	if m := rolloutName.FindStringSubmatch(filepath.Base(path)); m != nil {
		return m[1]
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

// path is c's recorded transcript, else the one its home holds.
func (codexReader) path(c registry.Chat) (string, error) {
	if statFile(c.TranscriptPath) == nil {
		return c.TranscriptPath, nil
	}
	return (codexReader{}).Locate(c.Home, c.SessionID)
}

func (codexReader) Open(c registry.Chat) (Source, error) {
	path, err := (codexReader{}).path(c)
	if err != nil {
		return nil, err
	}
	return &fileSource{path: path, parse: codexEntries}, nil
}

// Locate asks state_5.sqlite for the thread's rollout path, then globs sessions/ and
// archived_sessions/. A store that could not be read is reported only when the glob finds nothing.
func (codexReader) Locate(home, sessionID string) (string, error) {
	if err := cleanID(sessionID); err != nil {
		return "", err
	}
	path, sqlErr := rolloutFromState(home, sessionID)
	if path != "" {
		return path, nil
	}
	files, walkErr := walkFiles([]string{filepath.Join(home, "sessions"), filepath.Join(home, "archived_sessions")}, func(name string) bool {
		m := rolloutName.FindStringSubmatch(name)
		return m != nil && strings.HasPrefix(m[1], strings.ToLower(sessionID))
	})
	if p := newest(files); p != "" {
		return p, nil
	}
	if err := errors.Join(sqlErr, walkErr); err != nil {
		return "", fmt.Errorf("locate %s under %s: %w", sessionID, home, err)
	}
	return "", fmt.Errorf("%w for %s under %s", ErrNotFound, sessionID, home)
}

// rolloutFromState is the rollout path state_5.sqlite holds for the exact thread id, when the file exists.
func rolloutFromState(home, thread string) (string, error) {
	rows, done, err := codexState(home, `SELECT rollout_path FROM threads WHERE id = ?`, thread)
	if err != nil || rows == nil {
		return "", err
	}
	defer done()
	var path string
	if rows.Next() {
		if err := rows.Scan(&path); err != nil {
			return "", fmt.Errorf("read the threads of %s: %w", home, err)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read the threads of %s: %w", home, err)
	}
	if path == "" || statFile(path) != nil {
		return "", nil
	}
	return path, nil
}

// codexState runs query on home's state_5.sqlite, read-only; nil rows when
// home has none. The caller calls done once it read the rows.
func codexState(home, query string, args ...any) (rows *sql.Rows, done func(), err error) {
	db := filepath.Join(home, "state_5.sqlite")
	if _, err := os.Stat(db); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", db, err)
	}
	conn, err := sql.Open("sqlite", "file:"+db+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", db, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	rows, err = conn.QueryContext(ctx, query, args...)
	if err != nil {
		cancel()
		conn.Close()
		return nil, nil, fmt.Errorf("read %s: %w", db, err)
	}
	return rows, func() { rows.Close(); cancel(); conn.Close() }, nil
}

func (codexReader) Find(home, excerpt string) ([]Hit, error) {
	files, walkErr := walkFiles([]string{filepath.Join(home, "sessions"), filepath.Join(home, "archived_sessions")}, isRollout)
	hits, err := searchFiles("codex", excerpt, files, threadOf)
	return hits, errors.Join(walkErr, err)
}

// codexEntries maps one rollout line. The response_item message is the one
// record of a turn's text (its event_msg twin is skipped); function and custom
// tool calls are tool entries; developer and system messages, harness blocks and
// every other row type are skipped.
func codexEntries(line []byte) []Entry {
	var rec struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Payload   struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Input     string          `json:"input"`
		} `json:"payload"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &rec) != nil {
		return nil
	}
	p, at := rec.Payload, parseTime(rec.Timestamp)
	if rec.Type == "event_msg" && p.Type == "turn_aborted" {
		return aborted(at)
	}
	if rec.Type != "response_item" {
		return nil
	}
	switch p.Type {
	case "function_call":
		if p.Name != "" {
			return []Entry{{Role: RoleTool, Tool: p.Name, Text: p.Arguments, At: at}}
		}
	case "custom_tool_call":
		if p.Name != "" {
			return []Entry{{Role: RoleTool, Tool: p.Name, Text: p.Input, At: at}}
		}
	case "message":
		text := visible(p.Content)
		if (p.Role == RoleUser || p.Role == RoleAssistant) && text != "" && !(p.Role == RoleUser && junkPrompt(text)) {
			return []Entry{{Role: p.Role, Text: text, At: at}}
		}
	}
	return nil
}
