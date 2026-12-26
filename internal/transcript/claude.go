package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rezzminator/crosschat/internal/registry"
)

// claudeReader reads Claude Code's {home}/projects/{folder}/{session}.jsonl.
type claudeReader struct{}

// path is c's recorded transcript, else the one its home holds.
func (claudeReader) path(c registry.Chat) (string, error) {
	if statFile(c.TranscriptPath) == nil {
		return c.TranscriptPath, nil
	}
	return (claudeReader{}).Locate(c.Home, c.SessionID)
}

// TitleClaude appends the record /rename writes to c's transcript, whose last
// one is the session's title. No Claude may have the session open.
func TitleClaude(c registry.Chat, title string) error {
	path, err := (claudeReader{}).path(c)
	if err != nil {
		return err
	}
	line, err := json.Marshal(map[string]string{"type": "custom-title", "customTitle": title, "sessionId": c.SessionID})
	if err != nil {
		return fmt.Errorf("title %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("title %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("title %s: %w", path, err)
	}
	if size := info.Size(); size > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, size-1); err != nil {
			return fmt.Errorf("title %s: %w", path, err)
		}
		if last[0] != '\n' { // a killed Claude left its last line open
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("title %s: %w", path, err)
	}
	return nil
}

func (claudeReader) Open(c registry.Chat) (Source, error) {
	path, err := (claudeReader{}).path(c)
	if err != nil {
		return nil, err
	}
	return &fileSource{path: path, parse: claudeEntries}, nil
}

func (claudeReader) Locate(home, sessionID string) (string, error) {
	if err := cleanID(sessionID); err != nil {
		return "", err
	}
	return locateClaude(home, "*", sessionID)
}

// LocateProject is Locate within the one project folder slug.
func LocateProject(home, slug, sessionID string) (string, error) {
	if err := cleanID(sessionID); err != nil {
		return "", err
	}
	if err := CleanProject(slug); err != nil {
		return "", err
	}
	return locateClaude(home, slug, sessionID)
}

// CleanProject refuses what is not one project folder name.
func CleanProject(slug string) error {
	if slug == "" || slug == ".." || strings.ContainsAny(slug, `*?[]\/`) {
		return fmt.Errorf("%q is not a project folder name", slug)
	}
	return nil
}

func locateClaude(home, slug, sessionID string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(home, "projects", slug, sessionID+"*.jsonl"))
	if err != nil {
		return "", fmt.Errorf("locate %s under %s: %w", sessionID, home, err)
	}
	if p := newest(matches); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("%w for %s under %s", ErrNotFound, sessionID, home)
}

func (claudeReader) Find(home, excerpt string) ([]Hit, error) {
	files, err := filepath.Glob(filepath.Join(home, "projects", "*", "*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("list Claude Code sessions under %s: %w", home, err)
	}
	return searchFiles("claude", excerpt, files, func(p string) string {
		return strings.TrimSuffix(filepath.Base(p), ".jsonl")
	})
}

// claudeEntries maps one session line: user and assistant text, each tool use.
// Sidechains (sub-agents), compaction summaries, meta rows and every other type are skipped;
// the marker of an interrupted turn is that turn's end.
func claudeEntries(line []byte) []Entry {
	var rec struct {
		Type        string `json:"type"`
		Timestamp   string `json:"timestamp"`
		IsSidechain bool   `json:"isSidechain"`
		IsCompact   bool   `json:"isCompactSummary"`
		IsMeta      bool   `json:"isMeta"`
		Message     struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &rec) != nil || rec.IsSidechain || rec.IsCompact || rec.IsMeta {
		return nil
	}
	if rec.Type != RoleUser && rec.Type != RoleAssistant {
		return nil
	}
	at := parseTime(rec.Timestamp)
	var out []Entry
	text := visible(rec.Message.Content)
	if rec.Type == RoleUser && strings.HasPrefix(text, "[Request interrupted by user") {
		return aborted(at)
	}
	if text != "" && !(rec.Type == RoleUser && junkPrompt(text)) {
		out = append(out, Entry{Role: rec.Type, Text: text, At: at})
	}
	var blocks []struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(rec.Message.Content, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "tool_use" && b.Name != "" {
				out = append(out, Entry{Role: RoleTool, Tool: b.Name, Text: strings.TrimSpace(string(b.Input)), At: at})
			}
		}
	}
	return out
}
