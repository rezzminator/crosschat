package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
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
	Wake         bool // a closed receiver gets it in one headless turn, unasked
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

// queryWaiting is every pending message of one chat that may go now, oldest
// first, with the head of its body. A row with an after_id waits until that
// message was delivered and its chat finished a turn after the delivery, with
// an answer or an error, and is idle again.
var queryWaiting = `SELECT message_id, substr(body, 1, 200), attempts, interrupt FROM message
WHERE to_chat = ? AND delivered_at = 0 AND claimed_at = 0 AND ` + afterSettled("message") + ` ORDER BY message_id`

// command is how a body starts that is typed as the engine's own command
// instead of read as a message: "/compact", "/review main", never "/a/path".
var command = regexp.MustCompile(`^/[A-Za-z][\w:-]*(\s|$)`)

// IsCommand reports whether body is a command of the receiver's engine.
func IsCommand(body string) bool { return command.MatchString(body) }

// afterSettled is the SQL condition that the message row m may go: it has no
// after_id, or that message was delivered and its chat is idle again after a
// turn that ended past the delivery. A command may start no turn: it has
// settled once its chat was idle commandSettle after the delivery.
// shortcut: SQL reads any body starting "/{letter}" as a command; a path as
// a first word lets the next message go early when its turn starts late.
func afterSettled(m string) string {
	return `(` + m + `.after_id = 0 OR EXISTS (SELECT 1 FROM message p JOIN chat c ON c.chat_id = p.to_chat
  WHERE p.message_id = ` + m + `.after_id AND p.delivered_at > 0 AND c.state IN ('idle','ended') AND (max(c.last_answer_at, c.last_error_at) > p.delivered_at
    OR (p.body GLOB '/[A-Za-z]*' AND p.delivered_at < CAST(unixepoch('subsec') * 1000 AS INTEGER) - ` + strconv.Itoa(commandSettle) + `))))`
}

// commandSettle is how long after its delivery, in ms, a command with an idle
// chat counts as done.
const commandSettle = 5000

// Send stores a message to a chat; from is nil when the sender is not a chat.
func (r *Registry) Send(ctx context.Context, to Chat, from *Chat, fromLabel, body string, awaitsAnswer bool) (int64, error) {
	return r.Post(ctx, Mail{To: to, From: from, FromLabel: fromLabel, Body: body, AwaitsAnswer: awaitsAnswer})
}

// Post stores one message, the door every message row goes through.
func (r *Registry) Post(ctx context.Context, m Mail) (int64, error) {
	id, err := post(ctx, r.db, m, clock().UnixMilli())
	if err == nil {
		r.ring(ctx, m.To.ChatID)
	}
	return id, err
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func post(ctx context.Context, db execer, m Mail, ms int64) (int64, error) {
	to := m.To
	if err := checkBody(m.Body); err != nil {
		return 0, err
	}
	fromChat := ""
	if m.From != nil {
		fromChat = m.From.ChatID
	}
	result, err := db.ExecContext(ctx, "INSERT INTO message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id, wake) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", to.ChatID, fromChat, m.FromLabel, m.Body, m.AwaitsAnswer, ms, m.AfterID, m.Interrupt, m.ScheduleID, m.Wake)
	if err != nil {
		return 0, fmt.Errorf("send to chat %s: %w", to.ChatID, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("send to chat %s: %w", to.ChatID, err)
	}
	return id, nil
}

// checkBody refuses a body no message row may hold.
func checkBody(body string) error {
	if len(body) > MaxBody {
		return fmt.Errorf("message is %d bytes; the limit is %d", len(body), MaxBody)
	}
	if body == "" {
		return errors.New("message is empty")
	}
	return nil
}

// queueChain stores mails in tx, each held until the turn of the one before it
// ended, the first following after, 0 none; last is the id of the last stored,
// after when none was. A body no row may hold is named in refused and passed over.
func queueChain(ctx context.Context, tx *sql.Tx, after int64, mails []Mail) (last int64, refused, err error) {
	last = after
	for i, m := range mails {
		if bad := checkBody(m.Body); bad != nil {
			refused = errors.Join(refused, fmt.Errorf("then message %d of %d: %w", i+1, len(mails), bad))
			continue
		}
		m.AfterID = last
		id, err := post(ctx, tx, m, clock().UnixMilli())
		if err != nil {
			return after, refused, fmt.Errorf("then message %d of %d: %w", i+1, len(mails), err)
		}
		last = id
	}
	return last, refused, nil
}

// Claim marks what one delivery by by takes of chatID's pending mail and
// returns it oldest first: every message up to the first command. A command
// goes alone, by the wake path only, into an idle chat (a headless one starts
// a turn with it) or, asking to interrupt, a busy one. The wake path skips a
// message already released WakeAttempts times; such a command holds nothing back.
func (r *Registry) Claim(ctx context.Context, chatID, by string) ([]Message, error) {
	if by != ByWake && by != ByHook {
		return nil, fmt.Errorf("claim: unknown claimer %q", by)
	}
	ids, guard, err := r.claimable(ctx, chatID, by)
	if err != nil {
		return nil, fmt.Errorf("claim the mail of chat %s: %w", chatID, err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return r.take(ctx, chatID, by, ids, guard)
}

// commandGuard holds a command's claim to a chat still idle when it is taken.
const commandGuard = ` AND EXISTS (SELECT 1 FROM chat c WHERE c.chat_id = message.to_chat AND c.state = 'idle')`

// take claims ids, each only if it may still go: a turn may have begun since
// claimable read the chat.
func (r *Registry) take(ctx context.Context, chatID, by string, ids []any, guard string) ([]Message, error) {
	args := append([]any{clock().UnixMilli(), by}, ids...)
	// One statement: two claimers racing for a message never both get it.
	rows, err := r.db.QueryContext(ctx, "UPDATE message SET claimed_at = ?, claimed_by = ?, attempts = attempts + 1 WHERE delivered_at = 0 AND claimed_at = 0 AND "+afterSettled("message")+guard+" AND message_id IN (?"+strings.Repeat(", ?", len(ids)-1)+") RETURNING "+messageColumns, args...)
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

func (r *Registry) claimable(ctx context.Context, chatID, by string) (ids []any, guard string, err error) {
	rows, err := r.db.QueryContext(ctx, queryWaiting, chatID)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.Body, &m.Attempts, &m.Interrupt); err != nil {
			return nil, "", err
		}
		tired := m.Attempts >= WakeAttempts
		if tired && (by == ByWake || IsCommand(m.Body)) {
			continue
		}
		if !IsCommand(m.Body) {
			ids = append(ids, m.ID)
			continue
		}
		if by == ByHook || len(ids) > 0 {
			return ids, "", nil
		}
		if err := rows.Close(); err != nil {
			return nil, "", err
		}
		c, err := r.Get(ctx, chatID)
		if err != nil {
			return nil, "", err
		}
		switch {
		case m.Interrupt || c.Hosting == HostingHeadless:
			return []any{m.ID}, "", nil
		case c.State == StateIdle:
			return []any{m.ID}, commandGuard, nil
		}
		return nil, "", nil
	}
	return ids, "", rows.Err()
}

// Delivered marks claimed messages delivered now, all of them or none.
func (r *Registry) Delivered(ctx context.Context, ids ...int64) error {
	return r.DeliveredAt(ctx, clock(), ids...)
}

// markPause is how long DeliveredAt waits before it tries a refused mark again.
const markPause = 250 * time.Millisecond

// markLimit is how long DeliveredAt keeps trying a refused mark.
const markLimit = 30 * time.Second

// DeliveredAt marks claimed messages delivered at a moment already past, all
// of them or none: one statement. They are in their chat, and unmarked they
// would go in again: a refused mark is tried again for markLimit.
func (r *Registry) DeliveredAt(ctx context.Context, at time.Time, ids ...int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{at.UnixMilli()}
	for _, id := range ids {
		args = append(args, id)
	}
	query := "UPDATE message SET delivered_at = ?, failed_reason = '' WHERE message_id IN (?" + strings.Repeat(", ?", len(ids)-1) + ")"
	start, tries, outcome := time.Now(), 1, "done"
	_, err := r.db.ExecContext(ctx, query, args...)
	for ; err != nil && ctx.Err() == nil && time.Since(start) < markLimit; tries++ {
		select {
		case <-ctx.Done():
		case <-time.After(markPause):
		}
		_, err = r.db.ExecContext(ctx, query, args...)
	}
	if err != nil {
		outcome = "failed"
	}
	if tries > 1 {
		jsonlog.Info("registry", "delivery mark tried again", "messages", ids, "tries", tries, "ms", time.Since(start).Milliseconds(), "outcome", outcome)
	}
	if err != nil {
		return fmt.Errorf("mark messages %v delivered: %w", ids, err)
	}
	return nil
}

// stillClaimed holds while a claim is its claimer's own: one that expired and
// was taken again has another claimed_at.
const stillClaimed = "message_id = ? AND delivered_at = 0 AND claimed_at = ?"

// ErrClaimLost is a claim that expired and was taken again, or whose message
// was delivered meanwhile.
var ErrClaimLost = errors.New("its claim is another's by now")

// HandOver marks claimed messages delivered and runs put, which hands them to
// their chat: all of it or none. The marks stand only once put is through, so
// a process killed in it leaves the claims to expire. put must not use the
// registry, whose one connection is taken.
func (r *Registry) HandOver(ctx context.Context, msgs []Message, put func() error) error {
	return r.write(ctx, func(tx *sql.Tx) error {
		for _, m := range msgs {
			res, err := tx.ExecContext(ctx, "UPDATE message SET delivered_at = ?, failed_reason = '' WHERE "+stillClaimed, clock().UnixMilli(), m.ID, m.ClaimedAt)
			if err != nil {
				return fmt.Errorf("mark message %d delivered: %w", m.ID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("mark message %d delivered: %w", m.ID, err)
			}
			if n == 0 {
				return fmt.Errorf("message %d: %w", m.ID, ErrClaimLost)
			}
		}
		return put()
	})
}

// Release clears a message's claim and stores why its delivery failed.
// claimedAt is the claim's own time, as for Defer.
func (r *Registry) Release(ctx context.Context, id, claimedAt int64, reason string) error {
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET claimed_at = 0, claimed_by = '', failed_reason = ? WHERE "+stillClaimed, reason, id, claimedAt); err != nil {
		return fmt.Errorf("release message %d: %w", id, err)
	}
	return nil
}

// Defer clears a message's claim without counting the attempt: its receiver
// cannot take it yet, reason says why. claimedAt is the claim's own time: one
// that expired and was taken again is left to its new claimer.
func (r *Registry) Defer(ctx context.Context, id, claimedAt int64, reason string) error {
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET claimed_at = 0, claimed_by = '', attempts = max(attempts - 1, 0), failed_reason = ? WHERE "+stillClaimed, reason, id, claimedAt); err != nil {
		return fmt.Errorf("put message %d back: %w", id, err)
	}
	return nil
}

// NotePending stores on every undelivered message of chatID why it waits.
func (r *Registry) NotePending(ctx context.Context, chatID, reason string) error {
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET failed_reason = ? WHERE to_chat = ? AND delivered_at = 0", reason, chatID); err != nil {
		return fmt.Errorf("note on the mail of chat %s: %w", chatID, err)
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

// MailWaits reports whether any of chatIDs holds mail the wake path may still
// take, now or once what it waits for has happened.
func (r *Registry) MailWaits(ctx context.Context, chatIDs []string) (bool, error) {
	if len(chatIDs) == 0 {
		return false, nil
	}
	args := []any{WakeAttempts}
	for _, id := range chatIDs {
		args = append(args, id)
	}
	var waits bool
	if err := r.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM message WHERE delivered_at = 0 AND claimed_at = 0 AND attempts < ? AND to_chat IN (?"+strings.Repeat(", ?", len(chatIDs)-1)+"))", args...).Scan(&waits); err != nil {
		return false, fmt.Errorf("look for waiting mail: %w", err)
	}
	return waits, nil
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
