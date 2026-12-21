package registry

import (
	"database/sql"
	"path/filepath"
)

// Chat is one row of the chat table: a main session of an engine, which keeps
// its chat id across /clear, compaction, resume and reload.
type Chat struct {
	ChatID         string `json:"chat_id"`
	Engine         string `json:"engine"`
	SessionID      string `json:"session_id"`
	Home           string `json:"home"`
	Name           string `json:"name"`
	NameSource     string `json:"name_source"`
	Directory      string `json:"directory"`
	TranscriptPath string `json:"transcript_path"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	Origin         string `json:"origin"`
	HostPID        int    `json:"host_pid"`
	HostStart      string `json:"host_start"`
	Wake           string `json:"wake"`
	State          string `json:"state"`
	PromptCount    int    `json:"prompt_count"`
	LastPrompt     string `json:"last_prompt"`
	LastPromptAt   int64  `json:"last_prompt_at"`
	LastAnswer     string `json:"last_answer"`
	LastAnswerAt   int64  `json:"last_answer_at"`
	BornAt         int64  `json:"born_at"`
	UpdatedAt      int64  `json:"updated_at"`
	EndedAt        int64  `json:"ended_at"`
	EndReason      string `json:"end_reason"`
}

// States of a chat.
const (
	StateIdle    = "idle"
	StateBusy    = "busy"
	StateWaiting = "waiting"
	StateEnded   = "ended"
)

// Running reports whether the chat has not ended.
func (c Chat) Running() bool { return c.State != StateEnded }

// DisplayName is the stored name, else the folder's last element, "-" and the
// chat id's first 2 hex characters.
func (c Chat) DisplayName() string {
	if c.Name != "" {
		return c.Name
	}
	folder := filepath.Base(c.Directory)
	if c.Directory == "" || folder == "/" || folder == "." {
		folder = "chat"
	}
	prefix := c.ChatID
	if len(prefix) > 2 {
		prefix = prefix[:2]
	}
	return folder + "-" + prefix
}

// LastActivity is the time of the chat's latest prompt, answer or birth.
func (c Chat) LastActivity() int64 {
	return max(c.BornAt, c.LastPromptAt, c.LastAnswerAt, c.EndedAt)
}

const chatColumns = `chat_id, engine, session_id, home, name, name_source, directory, transcript_path, model, effort, origin, host_pid, host_start, wake, state, prompt_count, last_prompt, last_prompt_at, last_answer, last_answer_at, born_at, updated_at, ended_at, end_reason`

type scanner interface{ Scan(...any) error }

func scanChat(row scanner) (Chat, error) {
	var c Chat
	err := row.Scan(&c.ChatID, &c.Engine, &c.SessionID, &c.Home, &c.Name, &c.NameSource, &c.Directory, &c.TranscriptPath, &c.Model, &c.Effort, &c.Origin, &c.HostPID, &c.HostStart, &c.Wake, &c.State, &c.PromptCount, &c.LastPrompt, &c.LastPromptAt, &c.LastAnswer, &c.LastAnswerAt, &c.BornAt, &c.UpdatedAt, &c.EndedAt, &c.EndReason)
	return c, err
}

func scanChats(rows *sql.Rows) ([]Chat, error) {
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
