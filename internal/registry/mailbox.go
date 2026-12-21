package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Message is one row of the mailbox.
type Message struct {
	ID           int64  `json:"message_id"`
	ToChat       string `json:"to_chat"`
	FromChat     string `json:"from_chat"`
	FromLabel    string `json:"from_label"`
	Body         string `json:"body"`
	AwaitsAnswer bool   `json:"awaits_answer"`
	CreatedAt    int64  `json:"created_at"`
	ClaimedAt    int64  `json:"claimed_at"`
	ClaimedBy    string `json:"claimed_by"`
	Attempts     int    `json:"attempts"`
	DeliveredAt  int64  `json:"delivered_at"`
	FailedReason string `json:"failed_reason"`
	AfterID      int64  `json:"after_id"`    // delivered only once that message's turn settled
	Interrupt    bool   `json:"interrupt"`   // stop the running turn before delivering
	ScheduleID   int64  `json:"schedule_id"` // the schedule that fired it
}

// Mail is one message to store: Post's input.
type Mail struct {
	To           Chat
	From         *Chat // nil when the sender is not a chat
	FromLabel    string
	Body         string
	AwaitsAnswer bool
	Interrupt    bool
	AfterID      int64
	ScheduleID   int64
}

// MaxBody bounds a message body.
const MaxBody = 256 * 1024

// WakeAttempts is how many claims the wake path makes on one message before
// leaving it to the hook drain.
const WakeAttempts = 5

// Claimers of a message.
const (
	ByWake = "wake"
	ByHook = "hook"
)

const messageColumns = "message_id, to_chat, from_chat, from_label, body, awaits_answer, created_at, claimed_at, claimed_by, attempts, delivered_at, failed_reason, after_id, interrupt, schedule_id"

// queryClaim claims every pending message of one chat in one statement, so two
// claimers racing for a message never both get it. A row with an after_id
// waits until that message was delivered and its chat finished a turn after
// the delivery, with an answer or an error, and is idle again.
var queryClaim = `UPDATE message SET claimed_at = ?, claimed_by = ?, attempts = attempts + 1
WHERE to_chat = ? AND delivered_at = 0 AND claimed_at = 0 AND attempts < ? AND ` + afterSettled("message") + `
RETURNING ` + messageColumns

// afterSettled is the SQL condition that the message row m may go: it has no
// after_id, or that message was delivered and its chat is idle again after a
// turn that ended past the delivery.
func afterSettled(m string) string {
	return `(` + m + `.after_id = 0 OR EXISTS (SELECT 1 FROM message p JOIN chat c ON c.chat_id = p.to_chat
  WHERE p.message_id = ` + m + `.after_id AND p.delivered_at > 0 AND max(c.last_answer_at, c.last_error_at) > p.delivered_at AND c.state = 'idle'))`
}

// Send stores a message to a chat; from is nil when the sender is not a chat.
func (r *Registry) Send(ctx context.Context, to Chat, from *Chat, fromLabel, body string, awaitsAnswer bool) (int64, error) {
	return r.Post(ctx, Mail{To: to, From: from, FromLabel: fromLabel, Body: body, AwaitsAnswer: awaitsAnswer})
}

// Post stores one message, the door every message row goes through.
func (r *Registry) Post(ctx context.Context, m Mail) (int64, error) {
	return post(ctx, r.db, m, clock().UnixMilli())
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func post(ctx context.Context, db execer, m Mail, ms int64) (int64, error) {
	to := m.To
	if len(m.Body) > MaxBody {
		return 0, fmt.Errorf("message is %d bytes; the limit is %d", len(m.Body), MaxBody)
	}
	if m.Body == "" {
		return 0, errors.New("message is empty")
	}
	fromChat := ""
	if m.From != nil {
		fromChat = m.From.ChatID
	}
	result, err := db.ExecContext(ctx, "INSERT INTO message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)", to.ChatID, fromChat, m.FromLabel, m.Body, m.AwaitsAnswer, ms, m.AfterID, m.Interrupt, m.ScheduleID)
	if err != nil {
		return 0, fmt.Errorf("send to chat %s: %w", to.ChatID, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("send to chat %s: %w", to.ChatID, err)
	}
	return id, nil
}

// Claim marks every unclaimed, undelivered message of chatID as claimed by
// by and returns them oldest first. The wake path skips a message already
// released WakeAttempts times.
func (r *Registry) Claim(ctx context.Context, chatID, by string) ([]Message, error) {
	if by != ByWake && by != ByHook {
		return nil, fmt.Errorf("claim: unknown claimer %q", by)
	}
	limit := WakeAttempts
	if by == ByHook {
		limit = 1 << 30
	}
	rows, err := r.db.QueryContext(ctx, queryClaim, clock().UnixMilli(), by, chatID, limit)
	if err != nil {
		return nil, fmt.Errorf("claim the mail of chat %s: %w", chatID, err)
	}
	out, err := scanMessages(rows)
	if err != nil {
		return nil, fmt.Errorf("claim the mail of chat %s: %w", chatID, err)
	}
	slices.SortFunc(out, func(a, b Message) int { return int(a.ID - b.ID) })
	return out, nil
}

// Delivered marks claimed messages delivered, all of them or none: one
// statement.
func (r *Registry) Delivered(ctx context.Context, ids ...int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{clock().UnixMilli()}
	for _, id := range ids {
		args = append(args, id)
	}
	query := "UPDATE message SET delivered_at = ?, failed_reason = '' WHERE message_id IN (?" + strings.Repeat(", ?", len(ids)-1) + ")"
	if _, err := r.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("mark messages %v delivered: %w", ids, err)
	}
	return nil
}

// Release clears a message's claim and stores why its delivery failed.
func (r *Registry) Release(ctx context.Context, id int64, reason string) error {
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET claimed_at = 0, claimed_by = '', failed_reason = ? WHERE message_id = ? AND delivered_at = 0", reason, id); err != nil {
		return fmt.Errorf("release message %d: %w", id, err)
	}
	return nil
}

// HasInterrupt reports whether chatID holds an undelivered, unclaimed
// message asking to interrupt its running turn.
func (r *Registry) HasInterrupt(ctx context.Context, chatID string) (bool, error) {
	var n int
	if err := r.db.QueryRowContext(ctx, "SELECT count(*) FROM message WHERE to_chat = ? AND interrupt = 1 AND delivered_at = 0 AND claimed_at = 0", chatID).Scan(&n); err != nil {
		return false, fmt.Errorf("read the interrupts of chat %s: %w", chatID, err)
	}
	return n > 0, nil
}

// Note stores reason on a message whatever its state: a delivery that went
// through with a caveat (not interrupted: why).
func (r *Registry) Note(ctx context.Context, id int64, reason string) error {
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET failed_reason = ? WHERE message_id = ?", reason, id); err != nil {
		return fmt.Errorf("note on message %d: %w", id, err)
	}
	return nil
}

// Message reads one message.
func (r *Registry) Message(ctx context.Context, id int64) (Message, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+messageColumns+" FROM message WHERE message_id = ?", id)
	if err != nil {
		return Message{}, fmt.Errorf("read message %d: %w", id, err)
	}
	out, err := scanMessages(rows)
	if err != nil {
		return Message{}, fmt.Errorf("read message %d: %w", id, err)
	}
	if len(out) == 0 {
		return Message{}, fmt.Errorf("read message %d: %w", id, sql.ErrNoRows)
	}
	return out[0], nil
}

// Unclaimed lists undelivered, unclaimed messages created more than olderThan
// ms ago, oldest first.
func (r *Registry) Unclaimed(ctx context.Context, olderThan int64) ([]Message, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+messageColumns+" FROM message WHERE delivered_at = 0 AND claimed_at = 0 AND created_at < ? ORDER BY message_id", clock().UnixMilli()-olderThan)
	if err != nil {
		return nil, fmt.Errorf("list unclaimed messages: %w", err)
	}
	out, err := scanMessages(rows)
	if err != nil {
		return nil, fmt.Errorf("list unclaimed messages: %w", err)
	}
	return out, nil
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.ToChat, &m.FromChat, &m.FromLabel, &m.Body, &m.AwaitsAnswer, &m.CreatedAt, &m.ClaimedAt, &m.ClaimedBy, &m.Attempts, &m.DeliveredAt, &m.FailedReason, &m.AfterID, &m.Interrupt, &m.ScheduleID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
