package transcript

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rezzminator/crosschat/internal/registry"
)

// ompReader reads omp's {home}/sessions/{folder}/{time}_{session}.jsonl. A
// sub-agent's file lies in a folder named as its session's file, one deeper.
type ompReader struct{}

// path is c's recorded transcript, else the one its home holds.
func (ompReader) path(c registry.Chat) (string, error) {
	if statFile(c.TranscriptPath) == nil {
		return c.TranscriptPath, nil
	}
	return (ompReader{}).Locate(c.Home, c.SessionID)
}

func (ompReader) Open(c registry.Chat) (Source, error) {
	path, err := (ompReader{}).path(c)
	if err != nil {
		return nil, err
	}
	return &fileSource{path: path, parse: ompEntries}, nil
}

func (ompReader) Locate(home, sessionID string) (string, error) {
	if err := cleanID(sessionID); err != nil {
		return "", err
	}
	matches, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*_"+sessionID+"*.jsonl"))
	if err != nil {
		return "", fmt.Errorf("locate %s under %s: %w", sessionID, home, err)
	}
	if p := newest(matches); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("%w for %s under %s", ErrNotFound, sessionID, home)
}

func (ompReader) Find(home, excerpt string) ([]Hit, error) {
	files, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*_*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("list omp sessions under %s: %w", home, err)
	}
	return searchFiles("omp", excerpt, files, OMPSessionOf)
}

func (ompReader) Facts(c registry.Chat) (Facts, error) {
	path, err := (ompReader{}).path(c)
	if err != nil {
		return Facts{}, err
	}
	f, err := fileFacts(path, ompFact, ompEntries)
	if err != nil {
		return Facts{}, err
	}
	m, err := ReadOMPMeta(path)
	f.Directory = m.Directory
	return f, err
}

// OMPSessionOf is the session id in the name of the omp session file at path,
// "" when it is named as none.
func OMPSessionOf(path string) string {
	_, id, _ := strings.Cut(strings.TrimSuffix(filepath.Base(path), ".jsonl"), "_")
	return id
}

var ompSessionDir = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}-\d{3}Z_(.+)$`)

// OMPMainSession is the session of the chat the omp session file at path
// belongs to: its own, or for a sub-agent's file, that of the outermost folder
// named as a session's; "" when the path names none.
func OMPMainSession(path string) string {
	parts := strings.Split(filepath.ToSlash(strings.TrimSuffix(path, ".jsonl")), "/")
	for _, part := range parts {
		if m := ompSessionDir.FindStringSubmatch(part); m != nil {
			return m[1]
		}
	}
	return ""
}

// OMPMeta is what the head of an omp session file says of the session.
type OMPMeta struct {
	Session   string
	Directory string
	Title     string
	Renamed   bool // a person's title, which omp's own never replaces
}

// ompMetaLimit bounds the two head lines: folders of a workspace are the longest part.
const ompMetaLimit = 1 << 20

// ReadOMPMeta reads the head of the session file at path: the title omp
// rewrites in place, absent from an older file, then the session's own line.
func ReadOMPMeta(path string) (OMPMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return OMPMeta{}, fmt.Errorf("read omp session: %w", err)
	}
	defer f.Close()
	type head struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		Cwd         string `json:"cwd"`
		Title       string `json:"title"`
		Source      string `json:"source"`
		TitleSource string `json:"titleSource"`
	}
	r := bufio.NewReader(io.LimitReader(f, ompMetaLimit))
	next := func() (h head, err error) {
		line, err := r.ReadBytes('\n')
		if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
			return h, fmt.Errorf("read omp session %s: %w", path, err)
		}
		if err := json.Unmarshal(line, &h); err != nil {
			return h, fmt.Errorf("read omp session %s: %w", path, err)
		}
		return h, nil
	}
	slot, err := next()
	if err != nil {
		return OMPMeta{}, err
	}
	session := slot
	if slot.Type == "title" {
		if session, err = next(); err != nil {
			return OMPMeta{}, err
		}
	} else {
		slot = head{}
	}
	if session.Type != "session" || session.ID == "" {
		return OMPMeta{}, fmt.Errorf("read omp session %s: its head names no session", path)
	}
	source := session.TitleSource
	if slot.Title != "" {
		source = slot.Source
	}
	return OMPMeta{session.ID, session.Cwd, cmp.Or(slot.Title, session.Title), source == "user"}, nil
}

// ompLine is one entry of an omp session file, the parts crosschat reads.
type ompLine struct {
	Type          string          `json:"type"`
	Timestamp     string          `json:"timestamp"`
	CustomType    string          `json:"customType"`
	Attribution   string          `json:"attribution"`
	Content       json.RawMessage `json:"content"`
	Model         string          `json:"model"`
	Role          string          `json:"role"`
	ThinkingLevel string          `json:"thinkingLevel"`
	Configured    string          `json:"configured"`
	Details       struct {
		Prompt string `json:"prompt"`
	} `json:"details"`
	Message struct {
		Role         string          `json:"role"`
		Content      json.RawMessage `json:"content"`
		Attribution  string          `json:"attribution"`
		Command      string          `json:"command"`
		Provider     string          `json:"provider"`
		Model        string          `json:"model"`
		StopReason   string          `json:"stopReason"`
		ErrorMessage string          `json:"errorMessage"`
		Usage        struct {
			Total int64 `json:"totalTokens"`
		} `json:"usage"`
	} `json:"message"`
}

func ompParse(line []byte) (rec ompLine, ok bool) {
	return rec, json.Unmarshal(bytes.TrimSpace(line), &rec) == nil
}

// prompt is what a person or another chat said to the model in rec, "" when it
// is no such entry: a user message, or a skill a person ran, as they typed it.
func (rec ompLine) prompt() string {
	switch {
	case rec.Type == "message" && rec.Message.Role == RoleUser:
		return visible(rec.Message.Content)
	case rec.Type == "custom_message" && rec.CustomType == "skill-prompt" && rec.Attribution == "user":
		return cmp.Or(rec.Details.Prompt, visible(rec.Content))
	}
	return ""
}

// ended reports whether an assistant message ended its turn: one that stopped
// for its tool calls is followed by their results.
func (rec ompLine) ended() bool {
	return rec.Type == "message" && rec.Message.Role == RoleAssistant && rec.Message.StopReason != "" && rec.Message.StopReason != "toolUse"
}

// ompEntries maps one session line: a prompt, an assistant's text and tool
// calls, a command a person ran with "!". What omp or an extension adds
// (developer messages, custom messages, tool results) is skipped.
func ompEntries(line []byte) []Entry {
	rec, ok := ompParse(line)
	if !ok {
		return nil
	}
	at := parseTime(rec.Timestamp)
	if text := rec.prompt(); text != "" {
		return []Entry{{Role: RoleUser, Text: text, At: at}}
	}
	if rec.Type != "message" {
		return nil
	}
	switch rec.Message.Role {
	case "bashExecution":
		return []Entry{{Role: RoleTool, Tool: "!", Text: rec.Message.Command, At: at}}
	case RoleAssistant:
	default:
		return nil
	}
	var out []Entry
	if text := visible(rec.Message.Content); text != "" {
		out = append(out, Entry{Role: RoleAssistant, Text: text, At: at})
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(rec.Message.Content, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "toolCall" && b.Name != "" {
				out = append(out, Entry{Role: RoleTool, Tool: b.Name, Text: strings.TrimSpace(string(b.Arguments)), At: at})
			}
		}
	}
	if rec.Message.StopReason == "aborted" {
		out = append(out, aborted(at)...)
	}
	return out
}

// ompFact folds one session line. The effort is the one chosen, "auto"
// included, not what omp made of it.
func ompFact(f *Facts, line []byte) {
	rec, ok := ompParse(line)
	if !ok {
		return
	}
	if text := rec.prompt(); text != "" {
		f.Turn = TurnOpen
		f.said([]Entry{{Role: RoleUser, Text: text, At: parseTime(rec.Timestamp)}}, RoleUser)
		return
	}
	switch rec.Type {
	case "thinking_level_change":
		f.Effort = cmp.Or(rec.Configured, rec.ThinkingLevel)
	case "model_change":
		if rec.Model != "" && (rec.Role == "" || rec.Role == "default") {
			f.Model = rec.Model
		}
	case "custom":
		if rec.CustomType == "session_exit" {
			f.Turn = TurnEnded
		}
	case "message":
		if rec.Message.Role != RoleAssistant {
			return
		}
		if rec.Message.Usage.Total > 0 {
			f.ContextTokens = rec.Message.Usage.Total
		}
		f.Turn = TurnOpen
		if !rec.ended() {
			return
		}
		f.Turn = TurnEnded
		if r := rec.Message.StopReason; r != "error" && r != "aborted" {
			f.said([]Entry{{Role: RoleAssistant, Text: visible(rec.Message.Content), At: parseTime(rec.Timestamp)}}, RoleAssistant)
		}
	}
}

// ompTurns: a person's prompt is a user message omp does not attribute to an
// agent, as it does what crosschat delivers and what other agents send.
func ompTurns(line []byte, sent string) []Entry {
	rec, ok := ompParse(line)
	if !ok {
		return nil
	}
	at := parseTime(rec.Timestamp)
	var out []Entry
	if text := rec.prompt(); text != "" {
		if strings.Contains(text, sent) {
			out = append(out, Entry{Role: RoleSent, At: at})
		}
		if rec.Message.Attribution != "agent" {
			out = append(out, Entry{Role: RoleUser, Text: text, At: at})
		}
		return out
	}
	if !rec.ended() {
		return nil
	}
	text := visible(rec.Message.Content)
	switch {
	case rec.Message.StopReason == "error":
		return []Entry{{Role: RoleAssistant, Tool: failedTurn, Text: cmp.Or(rec.Message.ErrorMessage, "the turn ended in an error"), At: at}}
	case rec.Message.StopReason == "aborted":
		return []Entry{{Role: RoleAssistant, Tool: silentTurn, Text: interrupted, At: at}}
	case text == "":
		return []Entry{{Role: RoleAssistant, Tool: silentTurn, Text: noAnswer, At: at}}
	}
	return []Entry{{Role: RoleAssistant, Text: text, At: at}}
}
