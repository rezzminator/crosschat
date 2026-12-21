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

const messageColumns = "message_id, to_chat, from_chat, from_label, body, awaits_answer, created_at, claimed_at, claimed_by, attempts, delivered_at, failed_reason"

// queryClaim claims every pending message of one chat in one statement, so two
// claimers racing for a message never both get it.
const queryClaim = "UPDATE message SET claimed_at = ?, claimed_by = ?, attempts = attempts + 1 WHERE to_chat = ? AND delivered_at = 0 AND claimed_at = 0 AND attempts < ? RETURNING " + messageColumns

// Send stores a message to a chat; from is nil when the sender is not a chat.
func (r *Registry) Send(ctx context.Context, to Chat, from *Chat, fromLabel, body string, awaitsAnswer bool) (int64, error) {
	if len(body) > MaxBody {
		return 0, fmt.Errorf("message is %d bytes; the limit is %d", len(body), MaxBody)
	}
	if body == "" {
		return 0, errors.New("message is empty")
	}
	fromChat := ""
	if from != nil {
		fromChat = from.ChatID
	}
	result, err := r.db.ExecContext(ctx, "INSERT INTO message(to_chat, from_chat, from_label, body, awaits_answer, created_at) VALUES (?, ?, ?, ?, ?, ?)", to.ChatID, fromChat, fromLabel, body, awaitsAnswer, clock().UnixMilli())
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
		if err := rows.Scan(&m.ID, &m.ToChat, &m.FromChat, &m.FromLabel, &m.Body, &m.AwaitsAnswer, &m.CreatedAt, &m.ClaimedAt, &m.ClaimedBy, &m.Attempts, &m.DeliveredAt, &m.FailedReason); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
