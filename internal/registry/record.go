package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/rezzminator/crosschat/internal/proc"
)

// Kind is what happened to a chat.
type Kind int

// Kinds of Event; zero is no event.
const (
	Start Kind = iota + 1
	Prompt
	Stop
	End
	Refresh
)

func (k Kind) String() string {
	switch k {
	case Start:
		return "start"
	case Prompt:
		return "prompt"
	case Stop:
		return "stop"
	case End:
		return "end"
	case Refresh:
		return "refresh"
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

// Event is one fact about one engine session, the only input Record takes.
type Event struct {
	Kind           Kind
	Engine         string // claude | codex | opencode | omp
	SessionID      string
	Home           string
	Source         string // Start: startup|resume|clear|compact|fork; End: the engine's reason
	Directory      string
	TranscriptPath string
	Model, Effort  string
	Name           string
	NameSource     string // auto | engine | user
	HostPID        int
	HostStart      string
	Wake           string
	State          string // Refresh only: a state the engine itself reports
	Prompt, Answer string
	At             time.Time
	ChatID         string // rule 8: the pending chat crosschat minted for this process
	WaitingFor     string // rule 10: what a waiting chat waits for
	Error          string // rule 10: the turn ended in this error
	Terminal       string // rule 11: the terminal.Ref the engine process runs in
	Said           Said   // rule 12: what the transcript of a chat no hook reports on says
	BornAt         int64  // when a chat this event mints began, 0 now
	Read           bool   // crosschat read this off the machine; no engine reported it
}

// Said is a chat's last prompt and answer as its transcript has them, with
// their times (Unix ms). Each is taken only when newer than what is stored.
type Said struct {
	Prompt   string
	PromptAt int64
	Answer   string
	AnswerAt int64
}

// Engines are the engines a chat can run on.
var Engines = []string{"claude", "codex", "opencode", "omp"}

// MaxText bounds a stored prompt or answer; longer text is cut with cutMarker.
const MaxText = 256 * 1024

const cutMarker = "\n[cut by crosschat at 256 KiB]"

// clock is the time source of every stored timestamp.
var clock = time.Now

var nameRank = map[string]int{"": 0, "auto": 1, "engine": 2, "user": 3}

// oneSessionPerProcess are the engines whose process shows one session at a
// time, so a new session in a process ends the chat it replaced.
var oneSessionPerProcess = map[string]bool{"claude": true, "codex": true, "omp": true}

func validEvent(e Event) error {
	if e.Kind < Start || e.Kind > Refresh {
		return fmt.Errorf("record: unknown event kind %d", int(e.Kind))
	}
	if !isEngine(e.Engine) {
		return fmt.Errorf("record: unknown engine %q", e.Engine)
	}
	if e.SessionID == "" {
		return errors.New("record: event has no session id")
	}
	if _, ok := nameRank[e.NameSource]; !ok {
		return fmt.Errorf("record: unknown name source %q", e.NameSource)
	}
	if e.Kind == Refresh && e.State != "" && e.State != StateIdle && e.State != StateBusy && e.State != StateWaiting {
		return fmt.Errorf("record: a refresh cannot set state %q", e.State)
	}
	if e.HostPID < 0 {
		return fmt.Errorf("record: host pid %d", e.HostPID)
	}
	return nil
}

func isEngine(name string) bool {
	for _, e := range Engines {
		if e == name {
			return true
		}
	}
	return false
}

// Record is the one door every write of a chat's facts goes through: it finds
// or mints the chat of e's session, moves the chat to a new session id,
// applies the state, fields and name the event carries, and ends the chat a
// new session replaced, all in one transaction.
func (r *Registry) Record(ctx context.Context, e Event) (Chat, error) {
	if err := validEvent(e); err != nil {
		return Chat{}, err
	}
	at := e.At
	if at.IsZero() {
		at = clock()
	}
	ms := at.UnixMilli()
	var out Chat
	err := r.write(ctx, func(tx *sql.Tx) error {
		waiting, stands, err := onHost(ctx, tx, &e)
		if err != nil {
			return err
		}
		if stands {
			out = waiting
			return nil
		}
		c, minted, err := findOrMint(ctx, tx, e, ms)
		if err != nil {
			return err
		}
		// An end read off a closed session's transcript is for a session nobody
		// holds: one recorded meanwhile has its own word.
		if e.Kind == End && e.Source == "stored" && !minted {
			out = c
			return nil
		}
		if e.Kind == End && c.runsElsewhere(e) {
			out = c
			return nil
		}
		// A process's stand-in session never takes a chat back from the real one.
		if c.SessionID != e.SessionID && strings.HasPrefix(e.SessionID, pendingPrefix) {
			out = c
			return nil
		}
		if err := takeOver(ctx, tx, &c, e, ms); err != nil {
			return err
		}
		if c.SessionID != e.SessionID {
			var held int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM session WHERE engine = ? AND session_id = ?", e.Engine, e.SessionID).Scan(&held); err != nil {
				return fmt.Errorf("record: read session %s: %w", e.SessionID, err)
			}
			if held == 0 {
				if _, err := tx.ExecContext(ctx, "INSERT INTO session(engine, session_id, chat_id, previous_session_id, source, started_at) VALUES (?, ?, ?, ?, ?, ?)", e.Engine, e.SessionID, c.ChatID, c.SessionID, sessionSource(e), ms); err != nil {
					return fmt.Errorf("record: append session %s to chat %s: %w", e.SessionID, c.ChatID, err)
				}
			}
			c.SessionID = e.SessionID
		}
		apply(&c, e, ms)
		if err := updateChat(ctx, tx, c); err != nil {
			return err
		}
		if (e.Kind == Start || minted) && c.Running() && oneSessionPerProcess[e.Engine] && c.HostPID > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE chat SET state = 'ended', ended_at = ?, end_reason = 'replaced', updated_at = ? WHERE host_pid = ? AND state != 'ended' AND engine = ? AND host_start = ? AND chat_id != ?", ms, ms, c.HostPID, c.Engine, c.HostStart, c.ChatID); err != nil {
				return fmt.Errorf("record: end the chats chat %s replaced: %w", c.ChatID, err)
			}
		}
		if e.Kind != Refresh && !e.Read {
			if _, err := tx.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", lastEventKey(e.Engine), fmt.Sprint(ms)); err != nil {
				return fmt.Errorf("record: note the last event of %s: %w", e.Engine, err)
			}
		}
		out = c
		return nil
	})
	if err != nil {
		return Chat{}, fmt.Errorf("record %s of %s session %s: %w", e.Kind, e.Engine, e.SessionID, err)
	}
	if e.Kind == Start {
		r.ring(ctx, out.ChatID) // mail queued while it was closed
	}
	return out, nil
}

func lastEventKey(engine string) string { return "last_event." + engine }

func sessionSource(e Event) string {
	if e.Kind == Start {
		return e.Source
	}
	return "adopted"
}

// onHost settles e against the running chat its process has. A chat still
// waiting there for its first session becomes e.ChatID, before what the
// process's environment says; stands is true, with that chat, when e knows no
// session itself and the process has a chat already.
func onHost(ctx context.Context, tx *sql.Tx, e *Event) (c Chat, stands bool, err error) {
	if e.Kind != Start && e.Kind != Prompt {
		e.ChatID = "" // the environment names a chat for the first session alone (rule 8)
	}
	if e.HostPID <= 0 || e.Kind == End || !oneSessionPerProcess[e.Engine] {
		return Chat{}, false, nil
	}
	rows, err := tx.QueryContext(ctx, queryOnHost, e.HostPID, e.Engine, e.HostStart)
	if err != nil {
		return Chat{}, false, fmt.Errorf("find the chat of host %d: %w", e.HostPID, err)
	}
	chats, err := scanChats(rows)
	if err != nil {
		return Chat{}, false, fmt.Errorf("find the chat of host %d: %w", e.HostPID, err)
	}
	nameless := strings.HasPrefix(e.SessionID, pendingPrefix)
	for _, c := range chats {
		switch {
		case nameless && c.SessionID != e.SessionID:
			return c, true, nil
		case !nameless && c.Pending():
			e.ChatID = c.ChatID
		}
	}
	return Chat{}, false, nil
}

// findOrMint is rules 1 and 8: the chat holding the session; else, for a
// Start after /clear or compaction, the one running chat of the same host
// process; else, for the first event of a process crosschat started or found
// waiting, the pending chat of that process (Event.ChatID); else a new chat.
func findOrMint(ctx context.Context, tx *sql.Tx, e Event, ms int64) (Chat, bool, error) {
	var chatID string
	err := tx.QueryRowContext(ctx, querySessionChat, e.Engine, e.SessionID).Scan(&chatID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Chat{}, false, fmt.Errorf("find session: %w", err)
	}
	if chatID == "" && e.Kind == Start && (e.Source == "clear" || e.Source == "compact") && e.HostPID > 0 {
		rows, err := tx.QueryContext(ctx, queryOnHost, e.HostPID, e.Engine, e.HostStart)
		if err != nil {
			return Chat{}, false, fmt.Errorf("find the chat of host %d: %w", e.HostPID, err)
		}
		same, err := scanChats(rows)
		if err != nil {
			return Chat{}, false, fmt.Errorf("find the chat of host %d: %w", e.HostPID, err)
		}
		if len(same) == 1 {
			return same[0], false, nil
		}
	}
	if chatID == "" && e.ChatID != "" && e.Kind != End {
		c, err := scanChat(tx.QueryRowContext(ctx, "SELECT "+chatColumns+" FROM chat WHERE chat_id = ? AND engine = ?", e.ChatID, e.Engine))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Chat{}, false, fmt.Errorf("read chat %s: %w", e.ChatID, err)
		}
		if err == nil && c.Pending() && c.EndReason != "replaced" { // a replaced one gave its place away (takeOver)
			return c, false, nil
		}
	}
	if chatID != "" {
		c, err := scanChat(tx.QueryRowContext(ctx, "SELECT "+chatColumns+" FROM chat WHERE chat_id = ?", chatID))
		if err != nil {
			return Chat{}, false, fmt.Errorf("read chat %s: %w", chatID, err)
		}
		return c, false, nil
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Chat{}, false, fmt.Errorf("mint chat id: %w", err)
	}
	origin := "adopted"
	if e.Kind == Start {
		origin = "started"
	}
	born := ms
	if e.BornAt > 0 {
		born = e.BornAt
	}
	c := Chat{ChatID: id.String(), Engine: e.Engine, SessionID: e.SessionID, Origin: origin, State: StateIdle, BornAt: born, UpdatedAt: ms, Hosting: HostingPane}
	if _, err := tx.ExecContext(ctx, "INSERT INTO chat(chat_id, engine, session_id, origin, state, born_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)", c.ChatID, c.Engine, c.SessionID, c.Origin, c.State, born, ms); err != nil {
		return Chat{}, false, fmt.Errorf("mint chat: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO session(engine, session_id, chat_id, source, started_at) VALUES (?, ?, ?, ?, ?)", e.Engine, e.SessionID, c.ChatID, sessionSource(e), ms); err != nil {
		return Chat{}, false, fmt.Errorf("mint chat session: %w", err)
	}
	return c, true, nil
}

// takeOver is rule 13: the process crosschat started for a pending chat took up a session chat c already has (its
// engine was told to resume or continue it). c runs on in that place, under that launch; the pending chat, which
// never had a session, ends hidden and its waiting mail and schedules go to c.
func takeOver(ctx context.Context, tx *sql.Tx, c *Chat, e Event, ms int64) error {
	if e.ChatID == "" || e.ChatID == c.ChatID || e.Kind == End {
		return nil
	}
	p, err := scanChat(tx.QueryRowContext(ctx, "SELECT "+chatColumns+" FROM chat WHERE chat_id = ? AND engine = ?", e.ChatID, e.Engine))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!p.Pending() || !p.Running()) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read chat %s: %w", e.ChatID, err)
	}
	c.Hosting, c.Launch = p.Hosting, p.Launch
	if p.Terminal != "" {
		c.Terminal = p.Terminal
	}
	if p.Space != "" {
		c.Space = p.Space
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{"UPDATE chat SET hosting = ?, launch = ?, space = ? WHERE chat_id = ?", []any{c.Hosting, c.Launch, c.Space, c.ChatID}},
		{"UPDATE chat SET state = 'ended', end_reason = 'replaced', ended_at = ?, killed_at = ?, updated_at = ? WHERE chat_id = ?", []any{ms, ms, ms, p.ChatID}},
		{"UPDATE message SET to_chat = ? WHERE to_chat = ? AND delivered_at = 0", []any{c.ChatID, p.ChatID}},
		{moveSchedules, []any{c.ChatID, c.ChatID, p.ChatID}},
	} {
		if _, err := tx.ExecContext(ctx, q.query, q.args...); err != nil {
			return fmt.Errorf("record: chat %s takes the place of %s: %w", c.ChatID, p.ChatID, err)
		}
	}
	return nil
}

// runsElsewhere reports whether e comes from another process than the live one c
// runs in. A restart leaves two on one session, and the old one's end may be
// recorded after the new one's start: it is not the chat's.
func (c Chat) runsElsewhere(e Event) bool {
	return c.Running() && e.HostPID != 0 && c.HostPID != 0 && (e.HostPID != c.HostPID || e.HostStart != c.HostStart) && proc.Alive(c.HostPID, c.HostStart)
}

// headlessEnds are the End reasons that close a headless chat: crosschat's own
// kill, end and reload; any other End is its turn's process exiting.
var headlessEnds = map[string]bool{"killed": true, "ended": true, "replaced": true}

// apply is rules 3 to 6 and 9 to 12: state, fields, name, the stored text,
// the wait, the turn error, the terminal and the transcript's word.
func apply(c *Chat, e Event, ms int64) {
	revive := func(state string) {
		c.State = state
		c.EndedAt = 0
		c.EndReason = ""
		c.KilledAt = 0
	}
	switch e.Kind {
	case Start:
		revive(StateIdle)
	case Prompt:
		revive(StateBusy)
		c.PromptCount++
		c.LastPrompt = cut(e.Prompt)
		c.LastPromptAt = ms
	case Stop:
		// The hook of a killed chat's dying process arrives late: it stays killed.
		if c.State == StateEnded && c.EndReason == "killed" {
			break
		}
		revive(StateIdle)
		c.LastAnswer = cut(e.Answer)
		c.LastAnswerAt = ms
	case End:
		if c.Hosting == HostingHeadless && !headlessEnds[e.Source] {
			// Rule 9: a headless turn's process ending leaves a running
			// chat idle and an ended one ended.
			if c.Running() {
				c.State = StateIdle
			}
			break
		}
		// A replaced chat's own process ends after its place was given away: that says nothing new.
		if c.State == StateEnded && c.EndReason == "replaced" && !headlessEnds[e.Source] {
			break
		}
		c.State = StateEnded
		c.EndedAt = ms
		c.EndReason = e.Source
		if e.Source == "killed" {
			c.KilledAt = ms
		}
	case Refresh:
		if e.State != "" && c.Running() {
			c.State = e.State
		}
	}
	if e.Error != "" && c.Running() {
		c.State = StateIdle
		c.LastError = cut(e.Error)
		c.LastErrorAt = ms
	}
	if c.State == StateWaiting {
		if e.WaitingFor != "" {
			c.WaitingFor = e.WaitingFor
		}
	} else {
		c.WaitingFor = ""
	}
	if e.Terminal != "" {
		c.Terminal = e.Terminal
	}
	if e.Said.PromptAt > c.LastPromptAt {
		c.LastPrompt, c.LastPromptAt = cut(e.Said.Prompt), e.Said.PromptAt
	}
	if e.Said.AnswerAt > c.LastAnswerAt {
		c.LastAnswer, c.LastAnswerAt = cut(e.Said.Answer), e.Said.AnswerAt
	}
	for _, field := range []struct {
		dst *string
		src string
	}{{&c.Directory, e.Directory}, {&c.TranscriptPath, e.TranscriptPath}, {&c.Model, e.Model}, {&c.Effort, e.Effort}, {&c.Home, e.Home}, {&c.HostStart, e.HostStart}, {&c.Wake, e.Wake}} {
		if field.src != "" {
			*field.dst = field.src
		}
	}
	if e.HostPID != 0 {
		c.HostPID = e.HostPID
	}
	if name := CleanName(e.Name); name != "" && c.Takes(e.NameSource) {
		c.Name = name
		c.NameSource = e.NameSource
	}
	c.UpdatedAt = ms
}

// Takes reports whether a name from source replaces c's: one a person gave
// outranks the engine's, which outranks an automatic one.
func (c Chat) Takes(source string) bool { return nameRank[source] >= nameRank[c.NameSource] }

// CleanName strips what a name may not hold: ':' (reserved for a machine
// prefix) and line breaks.
func CleanName(name string) string {
	return strings.TrimSpace(strings.NewReplacer(":", "", "\n", "", "\r", "").Replace(name))
}

// cut keeps text whole up to MaxText bytes, else cuts it on a character
// boundary and marks the cut.
func cut(text string) string {
	if len(text) <= MaxText {
		return text
	}
	end := MaxText
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + cutMarker
}

func updateChat(ctx context.Context, tx *sql.Tx, c Chat) error {
	_, err := tx.ExecContext(ctx, `UPDATE chat SET session_id = ?, home = ?, name = ?, name_source = ?, directory = ?, transcript_path = ?, model = ?, effort = ?, host_pid = ?, host_start = ?, wake = ?, state = ?, prompt_count = ?, last_prompt = ?, last_prompt_at = ?, last_answer = ?, last_answer_at = ?, updated_at = ?, ended_at = ?, end_reason = ?, terminal = ?, waiting_for = ?, last_error = ?, last_error_at = ?, killed_at = ? WHERE chat_id = ?`,
		c.SessionID, c.Home, c.Name, c.NameSource, c.Directory, c.TranscriptPath, c.Model, c.Effort, c.HostPID, c.HostStart, c.Wake, c.State, c.PromptCount, c.LastPrompt, c.LastPromptAt, c.LastAnswer, c.LastAnswerAt, c.UpdatedAt, c.EndedAt, c.EndReason, c.Terminal, c.WaitingFor, c.LastError, c.LastErrorAt, c.KilledAt, c.ChatID)
	if err != nil {
		return fmt.Errorf("write chat %s: %w", c.ChatID, err)
	}
	return nil
}
