package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
)

// Turns of Facts.
const (
	TurnUnknown = ""
	TurnOpen    = "open"
	TurnEnded   = "ended"
)

// Facts is what a transcript says about the run itself. A fact it does not
// state is zero, never a guess. Times are Unix ms.
type Facts struct {
	Prompt        string // the last prompt
	PromptAt      int64
	Answer        string // the last answer that ended a turn
	AnswerAt      int64
	Turn          string // whether the last turn is open or ended, "" when no record says
	Directory     string
	Model, Effort string
	ContextTokens int64 // what the last request filled of the context window
	ContextWindow int64
	Newest        Entry // the newest entry, zero without one
}

// factsTail is how much of a transcript file Facts reads, from its end: a
// fact older than that is not stated.
const factsTail = 2 << 20

// TailLines is the whole lines in the last limit bytes of the file at path.
func TailLines(path string, limit int64) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// A cut window starts one byte early: that byte tells whether its first line is whole.
	cut := info.Size() > limit
	var offset int64
	if cut {
		offset = info.Size() - limit - 1
	}
	tail, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return nil, err
	}
	lines := bytes.Split(tail, []byte("\n"))
	if cut {
		lines = lines[1:] // cut by the window, or empty when the window starts a line
	}
	return lines, nil
}

// FactsOf reads the facts of c's transcript; ErrNotFound when it has none.
func FactsOf(c registry.Chat) (Facts, error) {
	r, err := For(c.Engine)
	if err != nil {
		return Facts{}, err
	}
	return r.Facts(c)
}

// fileFacts folds the tail of the transcript file at path with fold.
func fileFacts(path string, fold func(f *Facts, line []byte), parse func(line []byte) []Entry) (Facts, error) {
	lines, err := TailLines(path, factsTail)
	if err != nil {
		return Facts{}, fmt.Errorf("read transcript %s: %w", path, err)
	}
	var f Facts
	for _, line := range lines {
		if len(bytes.TrimSpace(line)) > 0 {
			fold(&f, line)
		}
	}
	for i := len(lines) - 1; i >= 0 && f.Newest.Role == ""; i-- {
		if entries := parse(lines[i]); len(entries) > 0 {
			f.Newest = entries[len(entries)-1]
		}
	}
	return f, nil
}

// said notes the prompt or answer among entries.
func (f *Facts) said(entries []Entry, role string) {
	for _, e := range entries {
		if e.Role != role || e.At.IsZero() {
			continue
		}
		if role == RoleUser {
			f.Prompt, f.PromptAt = e.Text, e.At.UnixMilli()
		} else {
			f.Answer, f.AnswerAt = e.Text, e.At.UnixMilli()
		}
	}
}

func (claudeReader) Facts(c registry.Chat) (Facts, error) {
	path, err := (claudeReader{}).path(c)
	if err != nil {
		return Facts{}, err
	}
	return fileFacts(path, claudeFact, claudeEntries)
}

// claudeFact folds one session line. An answer is assistant text whose
// message stopped for anything but a tool call: text between two tool calls
// is commentary.
func claudeFact(f *Facts, line []byte) {
	var rec struct {
		Type        string `json:"type"`
		Cwd         string `json:"cwd"`
		Effort      any    `json:"effort"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Model      string `json:"model"`
			StopReason string `json:"stop_reason"`
			Usage      struct {
				Input   int64 `json:"input_tokens"`
				Read    int64 `json:"cache_read_input_tokens"`
				Created int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &rec) != nil || rec.IsSidechain {
		return
	}
	if rec.Cwd != "" {
		f.Directory = rec.Cwd
	}
	switch rec.Type {
	case RoleUser:
		f.said(claudeEntries(line), RoleUser)
	case RoleAssistant:
		// "<synthetic>" marks a record Claude Code wrote itself, no model's.
		if m := rec.Message.Model; m != "" && m != "<synthetic>" {
			f.Model = m
			if effort, ok := rec.Effort.(string); ok && effort != "" {
				f.Effort = effort
			}
		}
		// Every answered request carries its system prompt: a zero is no measurement.
		if n := rec.Message.Usage.Input + rec.Message.Usage.Read + rec.Message.Usage.Created; n > 0 {
			f.ContextTokens = n
		}
		if stop := rec.Message.StopReason; stop != "" && stop != "tool_use" {
			f.said(claudeEntries(line), RoleAssistant)
		}
	}
}

func (codexReader) Facts(c registry.Chat) (Facts, error) {
	path, err := (codexReader{}).path(c)
	if err != nil {
		return Facts{}, err
	}
	f, err := fileFacts(path, codexFact, codexEntries)
	if err == nil && f.Directory == "" {
		var meta CodexMeta
		if meta, err = ReadCodexMeta(path); err == nil {
			f.Directory = meta.Directory
		}
	}
	return f, err
}

// codexFact folds one rollout line. Codex writes commentary between the tool
// calls of a turn, so only its turn records tell an answer from it.
func codexFact(f *Facts, line []byte) {
	var rec struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Payload   struct {
			Type        string `json:"type"`
			Cwd         string `json:"cwd"`
			Model       string `json:"model"`
			Effort      string `json:"effort"`
			LastMessage string `json:"last_agent_message"`
			Info        *struct {
				Last *struct {
					Total int64 `json:"total_tokens"`
				} `json:"last_token_usage"`
				Window int64 `json:"model_context_window"`
			} `json:"info"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	p := rec.Payload
	if rec.Type == "turn_context" {
		for _, field := range []struct {
			dst *string
			src string
		}{{&f.Directory, p.Cwd}, {&f.Model, p.Model}, {&f.Effort, p.Effort}} {
			if field.src != "" {
				*field.dst = field.src
			}
		}
		return
	}
	switch p.Type {
	case "message":
		f.said(codexEntries(line), RoleUser)
	case "task_started":
		f.Turn = TurnOpen
	case "turn_aborted":
		f.Turn = TurnEnded
	case "task_complete":
		f.Turn = TurnEnded
		if at := parseTime(rec.Timestamp); p.LastMessage != "" && !at.IsZero() {
			f.Answer, f.AnswerAt = p.LastMessage, at.UnixMilli()
		}
	case "token_count":
		if p.Info == nil {
			return
		}
		if p.Info.Last != nil && p.Info.Last.Total > 0 {
			f.ContextTokens = p.Info.Last.Total
		}
		if p.Info.Window > 0 {
			f.ContextWindow = p.Info.Window
		}
	}
}

func (opencodeReader) Facts(c registry.Chat) (Facts, error) {
	ctx := context.Background()
	s, err := openStore(ctx, c.Home)
	if err != nil {
		return Facts{}, err
	}
	defer s.Close()
	id, err := s.session(ctx, c.SessionID)
	if err != nil {
		return Facts{}, err
	}
	msgs, err := s.messages(ctx, id)
	if err != nil {
		return Facts{}, err
	}
	var f Facts
	for _, m := range msgs {
		if entries := m.entries(s.lay.version); len(entries) > 0 {
			f.Newest = entries[len(entries)-1]
		}
		if m.role == RoleUser {
			f.said(m.entries(s.lay.version), RoleUser)
			f.Turn = TurnOpen
			continue
		}
		if m.role != RoleAssistant {
			continue
		}
		var d struct {
			ModelID    string `json:"modelID"`
			ProviderID string `json:"providerID"`
			Finish     string `json:"finish"`
			Error      any    `json:"error"`
			Path       struct {
				Cwd string `json:"cwd"`
			} `json:"path"`
			Tokens struct {
				Input, Output, Reasoning int64
				Cache                    struct{ Read, Write int64 }
			} `json:"tokens"`
		}
		if json.Unmarshal(m.data, &d) != nil {
			continue
		}
		if d.ModelID != "" {
			f.Model = strings.TrimPrefix(d.ProviderID+"/"+d.ModelID, "/")
		}
		if d.Path.Cwd != "" {
			f.Directory = d.Path.Cwd
		}
		if n := d.Tokens.Input + d.Tokens.Output + d.Tokens.Reasoning + d.Tokens.Cache.Read + d.Tokens.Cache.Write; n > 0 {
			f.ContextTokens = n
		}
		if m.streaming() || d.Finish == "tool-calls" {
			f.Turn = TurnOpen
			continue
		}
		f.Turn = TurnEnded
		if d.Error == nil {
			f.said(m.entries(s.lay.version), RoleAssistant)
		}
	}
	return f, nil
}

// CodexMeta is the first line of a rollout.
type CodexMeta struct {
	Thread    string
	Directory string
	SubAgent  bool   // its source is an object naming the parent thread
	Root      string // the person's thread it belongs to, a sub-agent's at any depth; "" where Codex wrote none
}

// codexMetaLimit bounds the first rollout line: it carries the base instructions.
const codexMetaLimit = 4 << 20

// ReadCodexMeta reads the session_meta line of the rollout at path.
func ReadCodexMeta(path string) (CodexMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return CodexMeta{}, fmt.Errorf("read rollout: %w", err)
	}
	defer f.Close()
	var line struct {
		Type    string `json:"type"`
		Payload struct {
			ID     string          `json:"id"`
			Root   string          `json:"session_id"`
			Cwd    string          `json:"cwd"`
			Source json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if err := json.NewDecoder(io.LimitReader(f, codexMetaLimit)).Decode(&line); err != nil {
		return CodexMeta{}, fmt.Errorf("read rollout %s: %w", path, err)
	}
	if line.Type != "session_meta" {
		return CodexMeta{}, fmt.Errorf("read rollout %s: its first line is %q, not session_meta", path, line.Type)
	}
	return CodexMeta{line.Payload.ID, line.Payload.Cwd, len(line.Payload.Source) > 0 && line.Payload.Source[0] == '{', line.Payload.Root}, nil
}

// IsRollout reports whether path is named as a Codex rollout.
func IsRollout(path string) bool { return isRollout(path[strings.LastIndexByte(path, '/')+1:]) }

// CodexThreads is the ids of the interactive threads in home that began in
// folder directory at or after since, the latest used first.
func CodexThreads(home, directory string, since time.Time) ([]string, error) {
	rows, done, err := codexState(home, `SELECT id FROM threads WHERE source = 'cli' AND cwd = ? AND created_at >= ? ORDER BY updated_at DESC`, directory, since.Unix())
	if err != nil || rows == nil {
		return nil, err
	}
	defer done()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list the threads of %s: %w", home, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the threads of %s: %w", home, err)
	}
	return ids, nil
}

// OpenCodeSession is one session of the OpenCode store.
type OpenCodeSession struct {
	ID, Title, Directory string
	Parent               string // the session a sub-agent's belongs to
}

// FindOpenCodeSession is session id of the store of home or, with id empty,
// the root session of folder directory used last and not before since;
// ErrNotFound when the store holds none.
func FindOpenCodeSession(home, id, directory string, since time.Time) (OpenCodeSession, error) {
	ctx := context.Background()
	s, err := openStore(ctx, home)
	if err != nil {
		return OpenCodeSession{}, err
	}
	defer s.Close()
	where, args := "id = ?", []any{id}
	if id == "" {
		where, args = "directory = ? AND time_updated >= ? AND COALESCE(parent_id, '') = '' ORDER BY time_updated DESC", []any{directory, since.UnixMilli()}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, directory, COALESCE(parent_id, '') FROM `+s.lay.session+` WHERE `+where+` LIMIT 1`, args...)
	if err != nil {
		return OpenCodeSession{}, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	defer rows.Close()
	var out OpenCodeSession
	if rows.Next() {
		if err := rows.Scan(&out.ID, &out.Title, &out.Directory, &out.Parent); err != nil {
			return OpenCodeSession{}, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
		}
	}
	if err := rows.Err(); err != nil {
		return OpenCodeSession{}, fmt.Errorf("read OpenCode store %s: %w", s.path, err)
	}
	if out.ID == "" {
		return OpenCodeSession{}, fmt.Errorf("%w: no session of %s in %s", ErrNotFound, directory, s.path)
	}
	return out, nil
}
