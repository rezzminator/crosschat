// Package transcript reads what a chat said, from each engine's own store: a
// Claude Code session file, a Codex rollout, OpenCode's SQLite database, an omp
// session file.
//
//   - Entry, Source, Hit, Reader, For, OpenPath, ErrNotFound: this file.
//   - Condensed, Render, Truncate, ExcerptNeedles: this file, the text side.
//   - jsonl.go: the file source and the searches Claude Code, Codex and omp share.
//   - claude.go, codex.go, opencode.go, omp.go: one Reader per engine.
//   - facts.go: Facts, what a transcript says about the run; TailLines; the Codex and OpenCode store lookups.
//   - turns.go: OpenTurns, the marks of a chat's turns: the text's arrival, a person's prompts, final answers.
//   - follow.go: Follow, the stream loop with its grep -C window.
package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rezzminator/crosschat/internal/registry"
)

// Roles of an Entry.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// Entry is one thing said in a chat. A tool entry carries the tool's name in
// Tool and its input, as the engine wrote it, in Text.
type Entry struct {
	Role string    `json:"role"` // user | assistant | tool
	Text string    `json:"text,omitempty"`
	Tool string    `json:"tool,omitempty"`
	At   time.Time `json:"at,omitzero"`
}

// Source is one chat's transcript, opened.
type Source interface {
	// Entries returns the entries from entry index from on and the index to
	// pass next time; called again it returns what the chat said since.
	Entries(from int) (entries []Entry, next int, err error)
}

// Hit is one transcript that holds an excerpt.
type Hit struct {
	Engine    string `json:"engine"`
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	Hits      int    `json:"hits"`    // how many of the excerpt's needles it holds
	Needles   int    `json:"needles"` // how many the excerpt has
	// The first and last time the transcript states, zero when it states none.
	First time.Time `json:"first,omitzero"`
	Last  time.Time `json:"last,omitzero"`
}

// UnreadError is one part of an engine's store a search could not read.
type UnreadError struct {
	Op, Path string
	Err      error
}

func (e *UnreadError) Error() string { return e.Op + " " + e.Path + ": " + e.Err.Error() }
func (e *UnreadError) Unwrap() error { return e.Err }

// Reader is one engine's transcripts.
type Reader interface {
	// Open opens the transcript of c.
	Open(c registry.Chat) (Source, error)
	// Locate is the transcript path of the session whose id starts with
	// sessionID in the engine home home; an ErrNotFound error when it holds none.
	Locate(home, sessionID string) (path string, err error)
	// Find lists the transcripts in home that hold excerpt, most needles
	// first. Hits and an error come together when some of the store could not
	// be read: an error is never "no match".
	Find(home, excerpt string) ([]Hit, error)
	// Facts reads what c's transcript says about the run.
	Facts(c registry.Chat) (Facts, error)
}

// ErrNotFound marks a transcript the engine home does not hold, as against one
// that could not be looked for.
var ErrNotFound = errors.New("no transcript")

// Engines are the engines with a Reader, in listing order.
var Engines = []string{"claude", "codex", "opencode", "omp"}

// For is the Reader of engine name.
func For(name string) (Reader, error) {
	switch name {
	case "claude":
		return claudeReader{}, nil
	case "codex":
		return codexReader{}, nil
	case "opencode":
		return opencodeReader{}, nil
	case "omp":
		return ompReader{}, nil
	}
	return nil, fmt.Errorf("unknown engine %q (want claude, codex, opencode or omp)", name)
}

// OpenPath opens a transcript file by its path: a Codex rollout by its name,
// an omp session by its first line, any other .jsonl as a Claude Code session.
func OpenPath(path string) (Source, string, error) {
	if filepath.Ext(path) != ".jsonl" {
		return nil, "", fmt.Errorf("%s is not a transcript file (.jsonl)", path)
	}
	engine, parse := "claude", claudeEntries
	if isRollout(filepath.Base(path)) {
		engine, parse = "codex", codexEntries
	}
	if err := statFile(path); err != nil {
		return nil, "", err
	}
	if engine == "claude" {
		if _, err := ReadOMPMeta(path); err == nil {
			engine, parse = "omp", ompEntries
		}
	}
	return &fileSource{path: path, parse: parse}, engine, nil
}

// Caps of a condensed line: a tool call is identified, a message recognised.
const (
	toolInputCap = 160
	textCap      = 220
)

// Condensed is one line for an entry: T tool, A assistant, U user.
func Condensed(e Entry) string {
	switch e.Role {
	case RoleTool:
		return "T " + e.Tool + "|" + flatten(Truncate(e.Text, toolInputCap))
	case RoleAssistant:
		return "A " + flatten(Truncate(e.Text, textCap))
	case RoleUser:
		return "U " + flatten(Truncate(e.Text, textCap))
	}
	return ""
}

// Raw is one entry in full: its role (the tool's name for a tool) and text.
func Raw(e Entry) string {
	if e.Role == RoleTool {
		return "tool " + e.Tool + " " + e.Text
	}
	return e.Role + " " + e.Text
}

// Render is entries as the plain text read and save print: `role: text`, a blank
// line between entries.
func Render(entries []Entry) string {
	var b strings.Builder
	for _, e := range entries {
		if e.Role == RoleTool {
			fmt.Fprintf(&b, "tool %s: %s\n\n", e.Tool, e.Text)
		} else {
			fmt.Fprintf(&b, "%s: %s\n\n", e.Role, e.Text)
		}
	}
	return b.String()
}

func flatten(s string) string { return strings.Join(strings.Fields(s), " ") }

// Truncate cuts to a byte budget without splitting a rune.
func Truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	for !utf8.ValidString(s) && s != "" {
		s = s[:len(s)-1]
	}
	return s
}

// ExcerptNeedles splits an excerpt into what a search looks for: its five
// longest lines of 20 or more characters with quote and list markers
// stripped, or the whole trimmed excerpt when no line is that long.
func ExcerptNeedles(excerpt string) []string {
	var lines []string
	for _, line := range strings.Split(excerpt, "\n") {
		line = strings.TrimRightFunc(strings.TrimLeftFunc(strings.TrimSuffix(line, "\r"), func(r rune) bool {
			return unicode.IsSpace(r) || strings.ContainsRune(">#*-", r)
		}), unicode.IsSpace)
		if len(line) >= 20 {
			lines = append(lines, line)
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return len(lines[i]) > len(lines[j]) })
	if len(lines) > 5 {
		lines = lines[:5]
	}
	if len(lines) == 0 {
		if q := strings.TrimSpace(excerpt); q != "" {
			lines = []string{q}
		}
	}
	return lines
}

// escaped is the needle as a transcript file holds it inside a JSON string
// (quotes, backslashes and line breaks escaped; < > & as they are).
func escaped(needle string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(needle)
	out := bytes.TrimSpace(b.Bytes())
	return out[1 : len(out)-1]
}

// rank orders hits most needles first, then by path and session.
func rank(hits []Hit) {
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.Hits != b.Hits {
			return a.Hits > b.Hits
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.SessionID < b.SessionID
	})
}

// parseTime reads an RFC 3339 stamp; the zero time for any other text.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// junkPrompt is a user message the harness wrote: an injected tag, a
// caveat, an interrupt marker, Codex's AGENTS.md block.
func junkPrompt(text string) bool {
	return strings.HasPrefix(text, "Caveat:") || strings.HasPrefix(text, "[Request") ||
		strings.HasPrefix(text, "# AGENTS.md instructions") ||
		len(text) >= 2 && text[0] == '<' && text[1] >= 'a' && text[1] <= 'z'
}

// aborted is the entry of a turn its person stopped, in the answer's place.
func aborted(at time.Time) []Entry {
	return []Entry{{Role: RoleAssistant, Text: "[turn aborted: interrupted]", At: at}}
}

// visible is a message body's text: a string as itself, a block list as the
// text blocks joined by blank lines, system reminders dropped.
func visible(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return stripReminders(text)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text", "input_text", "output_text":
			if t := stripReminders(b.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

func stripReminders(text string) string {
	for strings.HasPrefix(text, "<system-reminder>") {
		end := strings.Index(text, "</system-reminder>")
		if end < 0 {
			return ""
		}
		text = strings.TrimLeft(text[end+len("</system-reminder>"):], " \t\r\n")
	}
	return text
}
