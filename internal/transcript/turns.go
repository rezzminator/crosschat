package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/rezzminator/crosschat/internal/registry"
)

// The marks of a chat's turns are entries of their own kind: RoleSent, a row
// that brought the text waited for; RoleUser, a person's own prompt, as the
// engine marks one (a task's or an agent's report is none); RoleAssistant, the
// answer a turn ended with, Tool failedTurn when it ended in an error and
// silentTurn when it ended with no answer at all.
const (
	RoleSent   = "sent"
	failedTurn = "error"
	silentTurn = "none"

	noAnswer    = "the turn ended with no answer"
	interrupted = "the turn was interrupted before it answered"
)

// OpenTurns opens c's transcript as the marks of its turns; sent is the text
// whose arrival is marked. An engine version that does not mark a person's
// prompt yields no RoleUser entry.
func OpenTurns(c registry.Chat, sent string) (Source, error) {
	sent = strings.TrimSpace(sent) // an engine may trim what it takes
	switch c.Engine {
	case "claude":
		path, err := (claudeReader{}).path(c)
		if err != nil {
			return nil, err
		}
		return &fileSource{path: path, parse: func(line []byte) []Entry { return claudeTurns(line, sent) }}, nil
	case "codex":
		path, err := (codexReader{}).path(c)
		if err != nil {
			return nil, err
		}
		return &fileSource{path: path, parse: func(line []byte) []Entry { return codexTurns(line, sent) }}, nil
	case "omp":
		path, err := (ompReader{}).path(c)
		if err != nil {
			return nil, err
		}
		return &fileSource{path: path, parse: func(line []byte) []Entry { return ompTurns(line, sent) }}, nil
	}
	r, err := For(c.Engine)
	if err != nil {
		return nil, err
	}
	src, err := r.Open(c)
	if o, ok := src.(*opencodeSource); ok {
		return &opencodeTurns{opencodeSource: *o, sent: sent}, nil
	}
	return src, err
}

// holds reports whether any string inside the JSON value raw contains text.
func holds(raw []byte, text string) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	var in func(any) bool
	in = func(v any) bool {
		switch v := v.(type) {
		case string:
			return strings.Contains(v, text)
		case []any:
			for _, x := range v {
				if in(x) {
					return true
				}
			}
		case map[string]any:
			for _, x := range v {
				if in(x) {
					return true
				}
			}
		}
		return false
	}
	return in(v)
}

// claudeTurns: origin.kind "human" is a typed or queued prompt of a person;
// a background task's report says "task-notification", an agent's "peer".
func claudeTurns(line []byte, sent string) []Entry {
	var rec struct {
		Type        string `json:"type"`
		Timestamp   string `json:"timestamp"`
		IsSidechain bool   `json:"isSidechain"`
		IsCompact   bool   `json:"isCompactSummary"`
		IsMeta      bool   `json:"isMeta"`
		IsAPIError  bool   `json:"isApiErrorMessage"`
		Origin      struct {
			Kind string `json:"kind"`
		} `json:"origin"`
		Message struct {
			StopReason string          `json:"stop_reason"`
			Content    json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &rec) != nil || rec.IsSidechain || rec.IsCompact {
		return nil
	}
	at := parseTime(rec.Timestamp)
	var out []Entry
	switch rec.Type {
	case RoleUser, "attachment": // not queue-operation: it records a message before the chat takes it
		if holds(line, sent) {
			out = append(out, Entry{Role: RoleSent, At: at})
		}
		if rec.Type == RoleUser && !rec.IsMeta {
			switch {
			case rec.Origin.Kind == "human":
				out = append(out, Entry{Role: RoleUser, Text: visible(rec.Message.Content), At: at})
			case strings.HasPrefix(visible(rec.Message.Content), "[Request interrupted by user"):
				out = append(out, Entry{Role: RoleAssistant, Tool: silentTurn, Text: interrupted, At: at})
			}
		}
	case RoleAssistant:
		text, stop := visible(rec.Message.Content), rec.Message.StopReason
		switch {
		case rec.IsAPIError:
			out = append(out, Entry{Role: RoleAssistant, Tool: failedTurn, Text: text, At: at})
		case text != "" && stop != "" && stop != "tool_use":
			out = append(out, Entry{Role: RoleAssistant, Text: text, At: at})
		case stop == "end_turn":
			out = append(out, Entry{Role: RoleAssistant, Tool: silentTurn, Text: noAnswer, At: at})
		}
	}
	return out
}

// codexTurns: a person's prompt is a user message of provenance "user"; a
// sub-agent reports in an agent_message, the harness under other provenances.
func codexTurns(line []byte, sent string) []Entry {
	var rec struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Payload   struct {
			Type        string          `json:"type"`
			Role        string          `json:"role"`
			Content     json.RawMessage `json:"content"`
			LastMessage string          `json:"last_agent_message"`
			Metadata    struct {
				Items []struct {
					Provenance struct {
						Type string `json:"type"`
					} `json:"provenance"`
				} `json:"content_item_metadata"`
			} `json:"internal_chat_message_metadata_passthrough"`
		} `json:"payload"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &rec) != nil {
		return nil
	}
	p, at := rec.Payload, parseTime(rec.Timestamp)
	switch {
	case rec.Type == "event_msg" && p.Type == "task_complete" && p.LastMessage != "":
		return []Entry{{Role: RoleAssistant, Text: p.LastMessage, At: at}}
	case rec.Type == "event_msg" && p.Type == "task_complete":
		return []Entry{{Role: RoleAssistant, Tool: silentTurn, Text: noAnswer, At: at}}
	case rec.Type == "event_msg" && p.Type == "turn_aborted":
		return []Entry{{Role: RoleAssistant, Tool: silentTurn, Text: interrupted, At: at}}
	case rec.Type == "response_item" && p.Type == "message" && p.Role != RoleAssistant:
		var out []Entry
		if holds(p.Content, sent) {
			out = append(out, Entry{Role: RoleSent, At: at})
		}
		for _, item := range p.Metadata.Items {
			if p.Role == RoleUser && item.Provenance.Type == "user" {
				return append(out, Entry{Role: RoleUser, Text: visible(p.Content), At: at})
			}
		}
		return out
	}
	return nil
}

// opencodeTurns is an OpenCode session's marks, re-read whole on each call.
type opencodeTurns struct {
	opencodeSource
	sent string
}

// Entries implements Source; the cursor counts messages, and stays at one
// still being written, whose answer a later read finds: a person's queued
// prompt may already stand after it. A person's prompt is a user message with a
// text part that is not synthetic: a background task reports in synthetic parts.
func (o *opencodeTurns) Entries(from int) ([]Entry, int, error) {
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
	next := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- { // one a finished answer follows is abandoned
		if msgs[i].role != RoleAssistant {
			continue
		}
		if !msgs[i].streaming() {
			break
		}
		next = i
	}
	if from < 0 || from > len(msgs) { // a revert took messages away: read them all
		from = 0
	}
	var out []Entry
	for _, m := range msgs[from:] {
		out = append(out, m.turns(s.lay.version, o.sent)...)
	}
	return out, next, nil
}

func (m *opencodeMessage) turns(version int, sent string) []Entry {
	var d struct {
		Text   string `json:"text"`
		Finish string `json:"finish"`
		Error  any    `json:"error"`
	}
	_ = json.Unmarshal(m.data, &d) // an unreadable row has none of these; its parts still count
	var text []string
	for _, e := range m.entries(version) {
		if e.Role == RoleAssistant {
			text = append(text, e.Text)
		}
	}
	var out []Entry
	switch m.role {
	case RoleUser:
		arrived := holds(m.data, sent)
		person := version == 2 && d.Text != ""
		for _, raw := range m.parts {
			var p struct {
				Type      string `json:"type"`
				Synthetic bool   `json:"synthetic"`
				Ignored   bool   `json:"ignored"`
			}
			arrived = arrived || holds(raw, sent)
			person = person || (json.Unmarshal(raw, &p) == nil && p.Type == "text" && !p.Synthetic && !p.Ignored)
		}
		if arrived {
			out = append(out, Entry{Role: RoleSent, At: m.at})
		}
		if person {
			var said []string
			for _, e := range m.entries(version) {
				said = append(said, e.Text)
			}
			out = append(out, Entry{Role: RoleUser, Text: strings.Join(said, ""), At: m.at})
		}
	case RoleAssistant:
		switch {
		case m.streaming() || d.Finish == "tool-calls":
		case d.Error != nil:
			out = append(out, Entry{Role: RoleAssistant, Tool: failedTurn, Text: strings.Join(text, ""), At: m.at})
		case len(text) > 0:
			out = append(out, Entry{Role: RoleAssistant, Text: strings.Join(text, ""), At: m.at})
		case d.Finish != "":
			out = append(out, Entry{Role: RoleAssistant, Tool: silentTurn, Text: noAnswer, At: m.at})
		}
	}
	return out
}

// Failed reports a RoleAssistant mark of a turn that ended without an answer.
func (e Entry) Failed() bool { return e.Tool == failedTurn || e.Silent() }

// Silent reports a mark of a turn that ended with nothing said, which never
// takes the place of an answer already given.
func (e Entry) Silent() bool { return e.Tool == silentTurn }
