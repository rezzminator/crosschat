package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Schedule is one row of the schedule table: a message that fires at NextAt,
// once (EveryMS 0) or every EveryMS.
type Schedule struct {
	ID        int64  `json:"schedule_id"`
	ToChat    string `json:"to_chat"`
	FromChat  string `json:"from_chat"`
	Body      string `json:"body"`
	NextAt    int64  `json:"next_at"` // a once schedule that fired holds its fire time, negated
	EveryMS   int64  `json:"every_ms"`
	CreatedAt int64  `json:"created_at"`
	Wake      bool   `json:"wake"` // its messages wake a closed chat
}

// ErrNoSchedule is returned for a schedule id the registry does not hold.
var ErrNoSchedule = errors.New("no such schedule")

const scheduleColumns = "schedule_id, to_chat, from_chat, body, next_at, every_ms, created_at, wake"

// AddSchedule stores a schedule and returns its id.
func (r *Registry) AddSchedule(ctx context.Context, s Schedule) (int64, error) {
	if s.Body == "" || len(s.Body) > MaxBody {
		return 0, fmt.Errorf("schedule: the message is %d bytes; it must be 1 to %d", len(s.Body), MaxBody)
	}
	if s.EveryMS < 0 || s.NextAt <= 0 {
		return 0, fmt.Errorf("schedule: next %d, every %d ms", s.NextAt, s.EveryMS)
	}
	res, err := r.db.ExecContext(ctx, "INSERT INTO schedule(to_chat, from_chat, body, next_at, every_ms, created_at, wake) VALUES (?, ?, ?, ?, ?, ?, ?)", s.ToChat, s.FromChat, s.Body, s.NextAt, s.EveryMS, clock().UnixMilli(), s.Wake)
	if err != nil {
		return 0, fmt.Errorf("add a schedule for chat %s: %w", s.ToChat, err)
	}
	r.ring(ctx, s.ToChat) // its waker may rest past NextAt
	return res.LastInsertId()
}

// firedKeptMS is how long a once schedule that fired stays listed.
const firedKeptMS = 30 * 24 * 3600 * 1000

// Schedules lists every schedule still to fire, soonest first; with fired also
// each once schedule that fired in the last 30 days, before those.
func (r *Registry) Schedules(ctx context.Context, fired bool) ([]Schedule, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+scheduleColumns+" FROM schedule WHERE next_at > 0 OR ? ORDER BY next_at, schedule_id", fired)
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	out, err := scanSchedules(rows)
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	return out, nil
}

// LastFired is the newest message schedule id fired; false when it never did.
func (r *Registry) LastFired(ctx context.Context, id int64) (Message, bool, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+messageColumns+" FROM message WHERE schedule_id = ? ORDER BY message_id DESC LIMIT 1", id)
	if err != nil {
		return Message{}, false, fmt.Errorf("read the last fire of schedule %d: %w", id, err)
	}
	out, err := scanMessages(rows)
	if err != nil {
		return Message{}, false, fmt.Errorf("read the last fire of schedule %d: %w", id, err)
	}
	if len(out) == 0 {
		return Message{}, false, nil
	}
	return out[0], true, nil
}

// RemoveSchedule deletes one schedule.
func (r *Registry) RemoveSchedule(ctx context.Context, id int64) error {
	res, err := r.db.ExecContext(ctx, "DELETE FROM schedule WHERE schedule_id = ?", id)
	if err != nil {
		return fmt.Errorf("remove schedule %d: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(fmt.Errorf("remove schedule %d: %w", id, ErrNoSchedule), err)
	}
	return nil
}

// moveSchedules hands every schedule still to fire for a chat to the chat that took its place (arguments:
// new, new, old), id, times and text kept; one the chat set for itself is then set by its successor. A
// fired once schedule stays as history, and those the chat set for others stay as they are.
const moveSchedules = "UPDATE schedule SET to_chat = ?, from_chat = CASE from_chat WHEN to_chat THEN ? ELSE from_chat END WHERE to_chat = ? AND next_at > 0"

// MoveSchedules hands chat from's schedules to chat to.
func (r *Registry) MoveSchedules(ctx context.Context, from, to string) error {
	if _, err := r.db.ExecContext(ctx, moveSchedules, to, to, from); err != nil {
		return fmt.Errorf("move the schedules of chat %s to %s: %w", from, to, err)
	}
	return nil
}

// scheduleDue is the SQL condition of a schedule FireDue acts on: one due, or
// one long fired. Its arguments: now, and firedKeptMS less now.
const scheduleDue = "(next_at BETWEEN 1 AND ? OR next_at BETWEEN ? AND -1)"

// FireDue turns every schedule due at now into a message, in one transaction:
// a once schedule is marked fired and dropped 30 days later, a repeating one
// moves to its first time after now, and a waking one lifts its chat's kill. It returns the chats that got mail, once each.
// With nothing due it only reads, taking no write lock.
func (r *Registry) FireDue(ctx context.Context, now time.Time) ([]string, error) {
	ms := now.UnixMilli()
	var due bool
	if err := r.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schedule WHERE "+scheduleDue+")", ms, firedKeptMS-ms).Scan(&due); err != nil {
		return nil, fmt.Errorf("fire due schedules: %w", err)
	}
	if !due {
		return nil, nil
	}
	var chats []string
	err := r.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM schedule WHERE next_at BETWEEN ? AND -1", firedKeptMS-ms); err != nil {
			return fmt.Errorf("drop old fired schedules: %w", err)
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+scheduleColumns+" FROM schedule WHERE next_at BETWEEN 1 AND ? ORDER BY next_at, schedule_id", ms)
		if err != nil {
			return err
		}
		due, err := scanSchedules(rows)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, s := range due {
			var from *Chat
			if s.FromChat != "" {
				from = &Chat{ChatID: s.FromChat}
			}
			if _, err := post(ctx, tx, Mail{To: Chat{ChatID: s.ToChat}, From: from, FromLabel: "schedule #" + strconv.FormatInt(s.ID, 10), Body: s.Body, ScheduleID: s.ID, Wake: s.Wake}, ms); err != nil {
				return fmt.Errorf("fire schedule %d: %w", s.ID, err)
			}
			if s.Wake {
				// Waking a killed chat brings it back, as opening it does.
				if _, err := tx.ExecContext(ctx, "UPDATE chat SET killed_at = 0 WHERE chat_id = ?", s.ToChat); err != nil {
					return fmt.Errorf("fire schedule %d: lift the kill of its chat: %w", s.ID, err)
				}
			}
			next := -ms
			if s.EveryMS > 0 {
				next = s.NextAt + ((ms-s.NextAt)/s.EveryMS+1)*s.EveryMS
			}
			if _, err := tx.ExecContext(ctx, "UPDATE schedule SET next_at = ? WHERE schedule_id = ?", next, s.ID); err != nil {
				return fmt.Errorf("move schedule %d on: %w", s.ID, err)
			}
			if !seen[s.ToChat] {
				seen[s.ToChat] = true
				chats = append(chats, s.ToChat)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fire due schedules: %w", err)
	}
	for _, id := range chats {
		r.ring(ctx, id)
	}
	return chats, nil
}

// NextDue is when the next schedule fires, in Unix ms; 0 with none.
func (r *Registry) NextDue(ctx context.Context) (int64, error) {
	var at sql.NullInt64
	if err := r.db.QueryRowContext(ctx, "SELECT min(next_at) FROM schedule WHERE next_at > 0").Scan(&at); err != nil {
		return 0, fmt.Errorf("read the next schedule: %w", err)
	}
	return at.Int64, nil
}

func scanSchedules(rows *sql.Rows) ([]Schedule, error) {
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		var s Schedule
		if err := rows.Scan(&s.ID, &s.ToChat, &s.FromChat, &s.Body, &s.NextAt, &s.EveryMS, &s.CreatedAt, &s.Wake); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
