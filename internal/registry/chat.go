package registry

import (
	"database/sql"
	"path/filepath"
	"strings"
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
	Hosting        string `json:"hosting"`  // pane | headless
	Terminal       string `json:"terminal"` // a terminal.Ref, "" unknown
	// Launch is the JSON launch.Spec; it may hold secrets in its environment,
	// so it is never printed or logged.
	Launch      string `json:"-"`
	ParentChat  string `json:"parent_chat"`
	Space       string `json:"space"`
	WaitingFor  string `json:"waiting_for"`
	LastError   string `json:"last_error"`
	LastErrorAt int64  `json:"last_error_at"`
	KillAt      int64  `json:"kill_at"`   // a pending kill, 0 none
	KilledAt    int64  `json:"killed_at"` // hidden from ls by a kill, 0 not
	RunnerPID   int    `json:"runner_pid"`
	RunnerStart string `json:"runner_start"`
}

// Hostings of a chat.
const (
	HostingPane     = "pane"
	HostingHeadless = "headless"
)

// PendingSession is the session id of a chat crosschat minted before its
// engine named a session.
func PendingSession(chatID string) string { return pendingPrefix + chatID }

const pendingPrefix = "pending:"

// Pending reports whether the chat's engine has not named its session yet.
func (c Chat) Pending() bool { return strings.HasPrefix(c.SessionID, pendingPrefix) }

// States of a chat.
const (
	StateIdle    = "idle"
	StateBusy    = "busy"
	StateWaiting = "waiting"
	StateEnded   = "ended"
)

// Running reports whether the chat has not ended.
func (c Chat) Running() bool { return c.State != StateEnded }

// Unfound reports whether c is a Codex chat started in a pane whose process is
// not known yet: Codex reports nothing before the first prompt.
func (c Chat) Unfound() bool {
	return c.Running() && c.Engine == "codex" && c.Hosting == HostingPane && c.Pending() && c.Terminal != "" && c.HostPID == 0
}

// Unprompted reports whether no prompt of the chat is known, from a hook or its transcript.
func (c Chat) Unprompted() bool { return c.PromptCount == 0 && c.LastPromptAt == 0 }

// DisplayName is the stored name, else the folder's last element, "-" and the
// chat id's last 4 characters: its first ones are the time of birth, which chats of one minute share.
func (c Chat) DisplayName() string {
	if c.Name != "" {
		return c.Name
	}
	folder := filepath.Base(c.Directory)
	if c.Directory == "" || folder == "/" || folder == "." {
		folder = "chat"
	}
	return folder + "-" + c.ChatID[max(0, len(c.ChatID)-4):]
}

// LastActivity is the time of the chat's latest prompt, answer or birth.
func (c Chat) LastActivity() int64 {
	return max(c.BornAt, c.LastPromptAt, c.LastAnswerAt, c.EndedAt)
}

const chatColumns = `chat_id, engine, session_id, home, name, name_source, directory, transcript_path, model, effort, origin, host_pid, host_start, wake, state, prompt_count, last_prompt, last_prompt_at, last_answer, last_answer_at, born_at, updated_at, ended_at, end_reason, hosting, terminal, launch, parent_chat, space, waiting_for, last_error, last_error_at, kill_at, killed_at, runner_pid, runner_start`

type scanner interface{ Scan(...any) error }

func scanChat(row scanner) (Chat, error) {
	var c Chat
	err := row.Scan(&c.ChatID, &c.Engine, &c.SessionID, &c.Home, &c.Name, &c.NameSource, &c.Directory, &c.TranscriptPath, &c.Model, &c.Effort, &c.Origin, &c.HostPID, &c.HostStart, &c.Wake, &c.State, &c.PromptCount, &c.LastPrompt, &c.LastPromptAt, &c.LastAnswer, &c.LastAnswerAt, &c.BornAt, &c.UpdatedAt, &c.EndedAt, &c.EndReason, &c.Hosting, &c.Terminal, &c.Launch, &c.ParentChat, &c.Space, &c.WaitingFor, &c.LastError, &c.LastErrorAt, &c.KillAt, &c.KilledAt, &c.RunnerPID, &c.RunnerStart)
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
