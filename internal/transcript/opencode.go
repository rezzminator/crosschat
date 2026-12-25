package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
)

// opencodeReader reads OpenCode's SQLite store, read-only. A 1.x store keeps
// `session`, `message` and `part` (JSON in `data`); a 2.x store `session_v2`,
// `session_message` and `session_part`, a user's text in the message and an
// assistant's items in session_part and in the message's own `content`. When a
// store holds both, the 2.x tables win, as they are the ones OpenCode now writes.
type opencodeReader struct{}

const opencodeStoreName = "opencode.db"

// storePath is the store for home: home itself when it holds opencode.db, else
// OpenCode's data directory ($XDG_DATA_HOME or ~/.local/share, then opencode).
func storePath(home string) string {
	if p := filepath.Join(home, opencodeStoreName); home != "" && statFile(p) == nil {
		return p
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(os.Getenv("HOME"), ".local", "share")
	}
	return filepath.Join(data, "opencode", opencodeStoreName)
}

// layout is the table names of one store layout.
type layout struct {
	version                int
	session, message, part string
	messageType            bool // the message row's role is its `type` column
}

var layouts = []layout{
	{2, "session_v2", "session_message", "session_part", true},
	{1, "session", "message", "part", false},
}

type store struct {
	db   *sql.DB
	path string
	lay  layout
}

func (s *store) Close() { s.db.Close() }

// openStore opens the store of home. A store that is missing is ErrNotFound; one
// that is there and cannot be read is an error that says so.
func openStore(ctx context.Context, home string) (*store, error) {
	path := storePath(home)
	if err := statFile(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: no OpenCode store at %s", ErrNotFound, path)
		}
		return nil, fmt.Errorf("OpenCode store %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open OpenCode store %s: %w", path, err)
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read OpenCode store %s: %w", path, err)
	}
	held := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			db.Close()
			return nil, fmt.Errorf("read OpenCode store %s: %w", path, err)
		}
		held[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read OpenCode store %s: %w", path, err)
	}
	for _, l := range layouts {
		if held[l.session] && held[l.message] && held[l.part] {
			return &store{db: db, path: path, lay: l}, nil
		}
	}
	db.Close()
	return nil, fmt.Errorf("OpenCode store %s holds no session tables", path)
}

// session is the full id of the one session whose id is id or starts with it.
func (s *store) session(ctx context.Context, id string) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM `+s.lay.session+` WHERE id = ?1 OR substr(id, 1, length(?1)) = ?1 ORDER BY id LIMIT 3`, id)
	if err != nil {
		return "", fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var got string
		if err := rows.Scan(&got); err != nil {
			return "", fmt.Errorf("read OpenCode store %s: %w", s.path, err)
		}
		if got == id {
			return got, nil
		}
		ids = append(ids, got)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("%w: no session %s in %s", ErrNotFound, id, s.path)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("session id %s is ambiguous in %s", id, s.path)
}

func (opencodeReader) Locate(home, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("no session id")
	}
	s, err := openStore(context.Background(), home)
	if err != nil {
		return "", err
	}
	defer s.Close()
	if _, err := s.session(context.Background(), sessionID); err != nil {
		return "", err
	}
	return s.path, nil
}

func (opencodeReader) Find(home, excerpt string) ([]Hit, error) {
	needles := ExcerptNeedles(excerpt)
	if len(needles) == 0 {
		return nil, errors.New("the excerpt holds nothing to search for")
	}
	ctx := context.Background()
	s, err := openStore(ctx, home)
	if errors.Is(err, ErrNotFound) {
		return nil, nil // no OpenCode here: nothing to search, nothing failed
	}
	if err != nil {
		return nil, err
	}
	defer s.Close()
	count := map[string]int{}
	for _, needle := range needles {
		// A v2 user message keeps its text in the message row, not in a part.
		q := `SELECT DISTINCT session_id FROM ` + s.lay.part + ` WHERE instr(data, ?1) > 0`
		if s.lay.version == 2 {
			q += ` UNION SELECT session_id FROM ` + s.lay.message + ` WHERE instr(data, ?1) > 0`
		}
		rows, err := s.db.QueryContext(ctx, q, string(escaped(needle)))
		if err != nil {
			return nil, fmt.Errorf("search OpenCode store %s: %w", s.path, err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("search OpenCode store %s: %w", s.path, err)
			}
			count[id]++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("search OpenCode store %s: %w", s.path, err)
		}
	}
	var hits []Hit
	for id, n := range count {
		var first, last int64
		q := `SELECT coalesce(min(time_created), 0), coalesce(max(time_created), 0) FROM ` + s.lay.message + ` WHERE session_id = ?`
		if err := s.db.QueryRowContext(ctx, q, id).Scan(&first, &last); err != nil {
			return nil, fmt.Errorf("search OpenCode store %s: %w", s.path, err)
		}
		hit := Hit{Engine: "opencode", SessionID: id, Path: s.path, Hits: n, Needles: len(needles)}
		if first != 0 {
			hit.First, hit.Last = time.UnixMilli(first).UTC(), time.UnixMilli(last).UTC()
		}
		hits = append(hits, hit)
	}
	rank(hits)
	return hits, nil
}

// opencodeSource re-reads one session's rows on each call: the store is the record, and a row set is small.
type opencodeSource struct {
	home, session string
}

func (opencodeReader) Open(c registry.Chat) (Source, error) {
	ctx := context.Background()
	s, err := openStore(ctx, c.Home)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	id, err := s.session(ctx, c.SessionID)
	if err != nil {
		return nil, err
	}
	return &opencodeSource{home: c.Home, session: id}, nil
}

type opencodeMessage struct {
	role  string
	at    time.Time
	data  json.RawMessage
	parts []json.RawMessage
}

func (o *opencodeSource) Entries(from int) ([]Entry, int, error) {
	ctx := context.Background()
	s, err := openStore(ctx, o.home)
	if err != nil {
		return nil, 0, err
	}
	defer s.Close()
	msgs, err := s.messages(ctx, o.session)
	if err != nil {
		return nil, 0, err
	}
	var all []Entry
	for i, m := range msgs {
		if i == len(msgs)-1 && m.streaming() {
			break // its parts still grow in place: the cursor must not pass them at a partial length
		}
		all = append(all, m.entries(s.lay.version)...)
	}
	if from < 0 || from > len(all) {
		from = len(all)
	}
	return all[from:], len(all), nil
}

func (s *store) messages(ctx context.Context, session string) ([]*opencodeMessage, error) {
	role := `json_extract(data, '$.role')`
	if s.lay.messageType {
		role = `type`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, `+role+`, time_created, data FROM `+s.lay.message+` WHERE session_id = ? ORDER BY time_created, id`, session)
	if err != nil {
		return nil, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	var msgs []*opencodeMessage
	byID := map[string]*opencodeMessage{}
	for rows.Next() {
		var id string
		var role sql.NullString
		var created int64
		var data sql.NullString
		if err := rows.Scan(&id, &role, &created, &data); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
		}
		m := &opencodeMessage{role: role.String, at: time.UnixMilli(created).UTC(), data: json.RawMessage(data.String)}
		msgs = append(msgs, m)
		byID[id] = m
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	order := `time_created, id`
	if s.lay.version == 2 {
		order = `time_created, ordinal`
	}
	prows, err := s.db.QueryContext(ctx, `SELECT message_id, data FROM `+s.lay.part+` WHERE session_id = ? ORDER BY `+order, session)
	if err != nil {
		return nil, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	defer prows.Close()
	for prows.Next() {
		var id string
		var data sql.NullString
		if err := prows.Scan(&id, &data); err != nil {
			return nil, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
		}
		if m := byID[id]; m != nil {
			m.parts = append(m.parts, json.RawMessage(data.String))
		}
	}
	if err := prows.Err(); err != nil {
		return nil, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	return msgs, nil
}

// entries maps one message: each text part, each tool part by its name and input.
// Reasoning, step and every other part type are skipped. A 2.x assistant's inline
// `content` items follow its session_part rows.
// streaming reports an assistant message OpenCode is still writing: its data
// has a time.created and no time.completed. A layout without time is complete.
func (m *opencodeMessage) streaming() bool {
	if m.role != RoleAssistant {
		return false
	}
	var d struct {
		Time *struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		} `json:"time"`
	}
	return json.Unmarshal(m.data, &d) == nil && d.Time != nil && d.Time.Created != 0 && d.Time.Completed == 0
}

func (m *opencodeMessage) entries(version int) []Entry {
	if m.role != RoleUser && m.role != RoleAssistant {
		return nil
	}
	parts := m.parts
	if version == 2 {
		var d struct {
			Text    string            `json:"text"`
			Content []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(m.data, &d) == nil {
			if m.role == RoleUser && d.Text != "" {
				parts = append([]json.RawMessage{mustJSON(map[string]string{"type": "text", "text": d.Text})}, parts...)
			}
			if m.role == RoleAssistant {
				parts = append(append([]json.RawMessage(nil), parts...), d.Content...)
			}
		}
	}
	var out []Entry
	for _, raw := range parts {
		var p struct {
			Type  string `json:"type"`
			Text  string `json:"text"`
			Tool  string `json:"tool"`
			Name  string `json:"name"`
			State struct {
				Input json.RawMessage `json:"input"`
			} `json:"state"`
		}
		if json.Unmarshal(raw, &p) != nil {
			continue
		}
		switch p.Type {
		case "text":
			if t := strings.TrimSpace(p.Text); t != "" {
				out = append(out, Entry{Role: m.role, Text: p.Text, At: m.at})
			}
		case "tool":
			name := p.Tool
			if name == "" {
				name = p.Name
			}
			if name != "" {
				out = append(out, Entry{Role: RoleTool, Tool: name, Text: strings.TrimSpace(string(p.State.Input)), At: m.at})
			}
		}
	}
	return out
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
