package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

// reloadStartGrace is how long a new order may wait for its worker to hold it.
const reloadStartGrace = time.Minute

// ReloadOrder is the pane restart a chat waits for: what the restarted process
// is started with, an empty field keeping the chat's own.
type ReloadOrder struct {
	Launch    string   `json:"launch"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Directory string   `json:"directory,omitempty"`
	Home      string   `json:"home,omitempty"`
	New       string   `json:"new,omitempty"` // the chat minted to take this one's place
	Force     bool     `json:"force,omitempty"`
	Hide      bool     `json:"hide,omitempty"`
	Then      []string `json:"then,omitempty"`
	At        int64    `json:"at"` // when it was asked, in ms
	// The worker that waits on the order; Taken once it restarts the pane for it.
	WorkerPID   int    `json:"worker_pid,omitempty"`
	WorkerStart string `json:"worker_start,omitempty"`
	Taken       bool   `json:"taken,omitempty"`
}

// Live reports whether a restart still comes of the order: its worker runs, or
// it is too new for one to have held it.
func (o ReloadOrder) Live(now time.Time) bool {
	if o.WorkerPID != 0 {
		return proc.Alive(o.WorkerPID, o.WorkerStart)
	}
	return now.Sub(time.UnixMilli(o.At)) < reloadStartGrace
}

// SetReload makes o the chat's one pending restart and returns the order it
// replaced, nil when none waited.
func (r *Registry) SetReload(ctx context.Context, chatID string, o ReloadOrder) (*ReloadOrder, error) {
	body, err := json.Marshal(o)
	if err != nil {
		return nil, fmt.Errorf("order the reload of chat %s: %w", chatID, err)
	}
	var previous *ReloadOrder
	err = r.write(ctx, func(tx *sql.Tx) error {
		old, ok, err := reloadOf(tx.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
		if err != nil {
			return err
		}
		if ok {
			previous = &old
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO reload (chat_id, body) VALUES (?, ?) ON CONFLICT (chat_id) DO UPDATE SET body = excluded.body", chatID, string(body))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("order the reload of chat %s: %w", chatID, err)
	}
	return previous, nil
}

// PendingReload is the chat's pending restart, false when none waits.
func (r *Registry) PendingReload(ctx context.Context, chatID string) (ReloadOrder, bool, error) {
	o, ok, err := reloadOf(r.db.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
	if err != nil {
		return ReloadOrder{}, false, fmt.Errorf("read the reload of chat %s: %w", chatID, err)
	}
	return o, ok, nil
}

// ClaimReload takes the chat's pending restart, one statement, so one caller
// wins it; at other than 0 takes it only while it is the order asked then.
func (r *Registry) ClaimReload(ctx context.Context, chatID string, at int64) (ReloadOrder, bool, error) {
	o, ok, err := reloadOf(r.db.QueryRowContext(ctx,
		"DELETE FROM reload WHERE chat_id = ? AND (? = 0 OR json_extract(body, '$.at') = ?) RETURNING body", chatID, at, at))
	if err != nil {
		return ReloadOrder{}, false, fmt.Errorf("claim the reload of chat %s: %w", chatID, err)
	}
	return o, ok, nil
}

// HoldReload records the worker pid on the order asked at, which it waits on,
// or with take restarts the pane for. False when that order is gone or taken.
func (r *Registry) HoldReload(ctx context.Context, chatID string, at int64, pid int, start string, take bool) (ReloadOrder, bool, error) {
	var held ReloadOrder
	ok, err := r.untaken(ctx, chatID, at, func(tx *sql.Tx, o ReloadOrder) error {
		o.WorkerPID, o.WorkerStart, o.Taken = pid, start, take
		body, err := json.Marshal(o)
		if err != nil {
			return err
		}
		held = o
		_, err = tx.ExecContext(ctx, "UPDATE reload SET body = ? WHERE chat_id = ?", string(body), chatID)
		return err
	})
	if err != nil {
		return ReloadOrder{}, false, fmt.Errorf("hold the reload of chat %s: %w", chatID, err)
	}
	return held, ok, nil
}

// RestoreReload puts previous, nil none, back in place of the order asked at.
// False, changing nothing, when a worker took that order or it is gone.
func (r *Registry) RestoreReload(ctx context.Context, chatID string, at int64, previous *ReloadOrder) (bool, error) {
	ok, err := r.untaken(ctx, chatID, at, func(tx *sql.Tx, _ ReloadOrder) error {
		if previous == nil {
			_, err := tx.ExecContext(ctx, "DELETE FROM reload WHERE chat_id = ?", chatID)
			return err
		}
		body, err := json.Marshal(previous)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE reload SET body = ? WHERE chat_id = ?", string(body), chatID)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("restore the reload of chat %s: %w", chatID, err)
	}
	return ok, nil
}

// untaken runs change under the write lock on the chat's order, if it is still
// the one asked at and no worker took it.
func (r *Registry) untaken(ctx context.Context, chatID string, at int64, change func(*sql.Tx, ReloadOrder) error) (bool, error) {
	found := false
	err := r.write(ctx, func(tx *sql.Tx) error {
		o, ok, err := reloadOf(tx.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
		if err != nil || !ok || o.At != at || o.Taken {
			return err
		}
		found = true
		return change(tx, o)
	})
	return found && err == nil, err
}

func reloadOf(row *sql.Row) (ReloadOrder, bool, error) {
	var body string
	var o ReloadOrder
	err := row.Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return o, false, nil
	}
	if err != nil {
		return o, false, err
	}
	if err := json.Unmarshal([]byte(body), &o); err != nil {
		return o, false, err
	}
	return o, true, nil
}
