package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// What the taken restart replaces, and a taken order this one was asked
	// behind: by them a restart whose worker died is made good.
	Old    *OldPane     `json:"old,omitempty"`
	Behind *ReloadOrder `json:"behind,omitempty"`
	// Half is a reload --new done at once, without a worker, that failed after
	// New was made: Then holds the messages New got, After the last one's id.
	Half  bool  `json:"half,omitempty"`
	After int64 `json:"after,omitempty"`
}

// OldPane is a pane as a restart found it.
type OldPane struct {
	Terminal string `json:"terminal"`
	PID      int    `json:"pid"`
	Start    string `json:"start"`
	Prompted bool   `json:"prompted,omitempty"` // the first then text is the new process's prompt
}

// inFlight is the restart a worker is making for the chat, nil when none: o
// itself or the one it was asked behind.
func (o *ReloadOrder) inFlight() *ReloadOrder {
	if o.Taken && o.Old != nil && o.Old.Terminal != "" {
		return o
	}
	return o.Behind
}

// Live reports whether a restart still comes of the order: its worker runs, or
// it is too new for one to have held it.
func (o ReloadOrder) Live(now time.Time) bool {
	if o.WorkerPID != 0 {
		return proc.Alive(o.WorkerPID, o.WorkerStart)
	}
	return now.Sub(time.UnixMilli(o.At)) < reloadStartGrace
}

// SetReload makes o the chat's one pending restart, behind one a worker is
// making, and returns the order it replaced, nil when none waited.
func (r *Registry) SetReload(ctx context.Context, chatID string, o ReloadOrder) (*ReloadOrder, error) {
	var previous *ReloadOrder
	err := r.write(ctx, func(tx *sql.Tx) error {
		old, ok, err := reloadOf(tx.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
		if err != nil {
			return err
		}
		if ok {
			previous = &old
			if flying := old.inFlight(); flying != nil {
				kept := *flying
				kept.Behind = nil
				o.Behind = &kept
			}
		}
		return putReload(ctx, tx, chatID, o)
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

// ClaimReload takes the chat's pending restart, so one caller wins it; at other
// than 0 takes it only while it is the order asked then. A restart in flight is
// no pending one: its own it leaves for EndRestart, one behind the order it
// takes stays.
func (r *Registry) ClaimReload(ctx context.Context, chatID string, at int64) (ReloadOrder, bool, error) {
	var taken ReloadOrder
	claimed := false
	err := r.write(ctx, func(tx *sql.Tx) error {
		o, ok, err := reloadOf(tx.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
		if err != nil || !ok || at != 0 && o.At != at {
			return err
		}
		switch flying := o.inFlight(); flying {
		case &o:
			return nil
		case nil:
			_, err = tx.ExecContext(ctx, "DELETE FROM reload WHERE chat_id = ?", chatID)
		default:
			err = putReload(ctx, tx, chatID, *flying)
		}
		taken, claimed = o, true
		return err
	})
	if err != nil {
		return ReloadOrder{}, false, fmt.Errorf("claim the reload of chat %s: %w", chatID, err)
	}
	return taken, claimed, nil
}

// HoldReload records the worker pid on the order asked at, which it waits on,
// or, with old, takes to restart that pane. False when that order is gone or taken.
func (r *Registry) HoldReload(ctx context.Context, chatID string, at int64, pid int, start string, old *OldPane) (ReloadOrder, bool, error) {
	var held ReloadOrder
	ok, err := r.untaken(ctx, chatID, at, func(tx *sql.Tx, o ReloadOrder) error {
		o.WorkerPID, o.WorkerStart, o.Taken, o.Old = pid, start, old != nil, old
		held = o
		return putReload(ctx, tx, chatID, o)
	})
	if err != nil {
		return ReloadOrder{}, false, fmt.Errorf("hold the reload of chat %s: %w", chatID, err)
	}
	return held, ok, nil
}

// RestoreReload puts previous, nil none, back in place of the order asked at;
// a restart in flight then stands as it stands now, not as previous had it. False, changing nothing, when a worker took that order or it is gone.
func (r *Registry) RestoreReload(ctx context.Context, chatID string, at int64, previous *ReloadOrder) (bool, error) {
	ok, err := r.untaken(ctx, chatID, at, func(tx *sql.Tx, o ReloadOrder) error {
		back := o.Behind
		if previous != nil && previous.inFlight() != previous {
			waited := *previous
			waited.Behind = o.Behind
			back = &waited
		}
		if back == nil {
			_, err := tx.ExecContext(ctx, "DELETE FROM reload WHERE chat_id = ?", chatID)
			return err
		}
		return putReload(ctx, tx, chatID, *back)
	})
	if err != nil {
		return false, fmt.Errorf("restore the reload of chat %s: %w", chatID, err)
	}
	return ok, nil
}

// InFlight lists by chat the restarts a worker is making. One that cannot be
// read is named in the error, the others listed beside it.
func (r *Registry) InFlight(ctx context.Context) (map[string]ReloadOrder, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT chat_id, body FROM reload WHERE body LIKE '%"old":{%'`)
	if err != nil {
		return nil, fmt.Errorf("list the restarts in flight: %w", err)
	}
	defer rows.Close()
	found := map[string]ReloadOrder{}
	var bad error
	for rows.Next() {
		var chatID, body string
		if err := rows.Scan(&chatID, &body); err != nil {
			return found, errors.Join(bad, fmt.Errorf("list the restarts in flight: %w", err))
		}
		var o ReloadOrder
		if err := json.Unmarshal([]byte(body), &o); err != nil {
			bad = errors.Join(bad, fmt.Errorf("read the reload of chat %s: %w", chatID, err))
			continue
		}
		if flying := o.inFlight(); flying != nil {
			found[chatID] = *flying
		}
	}
	if err := rows.Err(); err != nil {
		bad = errors.Join(bad, fmt.Errorf("list the restarts in flight: %w", err))
	}
	return found, bad
}

// PassRestart gives the chat's restart in flight from o's worker to another
// process; false when it is no longer o's worker that has it.
func (r *Registry) PassRestart(ctx context.Context, chatID string, o ReloadOrder, to proc.Process) (bool, error) {
	return r.flying(ctx, chatID, o.At, func(tx *sql.Tx, row, flying *ReloadOrder) (bool, error) {
		if flying.WorkerPID != o.WorkerPID || flying.WorkerStart != o.WorkerStart {
			return false, nil
		}
		flying.WorkerPID, flying.WorkerStart = to.PID, to.Start
		return true, putReload(ctx, tx, chatID, *row)
	})
}

// EndRestart drops the chat's restart in flight asked at, an order asked behind
// it staying; false when it was gone.
func (r *Registry) EndRestart(ctx context.Context, chatID string, at int64) (bool, error) {
	return r.flying(ctx, chatID, at, func(tx *sql.Tx, row, flying *ReloadOrder) (bool, error) {
		return true, endFlight(ctx, tx, chatID, row, flying)
	})
}

func endFlight(ctx context.Context, tx *sql.Tx, chatID string, row, flying *ReloadOrder) error {
	if row == flying {
		_, err := tx.ExecContext(ctx, "DELETE FROM reload WHERE chat_id = ?", chatID)
		return err
	}
	row.Behind = nil
	return putReload(ctx, tx, chatID, *row)
}

// FinishRestart ends the chat's restart in flight asked at and stores the
// messages it owes in one transaction, so a worker that dies at any point
// leaves both done or neither: prompt, nil none, is kept as delivered, its text
// having started the new process, and then follows it, each after the one
// before. It does nothing when that restart is gone. A message that cannot be
// stored as it is is named in the error, the others stored.
func (r *Registry) FinishRestart(ctx context.Context, chatID string, at int64, prompt *Mail, then []Mail) error {
	var bad error
	ended, err := r.flying(ctx, chatID, at, func(tx *sql.Tx, row, flying *ReloadOrder) (bool, error) {
		var after int64
		if prompt != nil {
			id, refused, err := queueChain(ctx, tx, 0, []Mail{*prompt})
			if err != nil {
				return false, err
			}
			if after, bad = id, refused; id != 0 {
				if _, err := tx.ExecContext(ctx, "UPDATE message SET delivered_at = ? WHERE message_id = ?", clock().UnixMilli(), id); err != nil {
					return false, err
				}
			}
		}
		_, refused, err := queueChain(ctx, tx, after, then)
		if err != nil {
			return false, err
		}
		bad = errors.Join(bad, refused)
		return true, endFlight(ctx, tx, chatID, row, flying)
	})
	if err != nil {
		return err
	}
	if ended && len(then) > 0 {
		r.ring(ctx, then[0].To.ChatID)
	}
	return bad
}

// QueueForReload stores mails for the chat taking chatID's place, each after
// the one before, the first after o.After, and notes in the order asked at how
// far the reload came: all of it or none. It returns o as it stands then. A
// message that cannot be stored as it is is named in the error, the others stored.
func (r *Registry) QueueForReload(ctx context.Context, chatID string, o ReloadOrder, mails []Mail) (ReloadOrder, error) {
	if len(mails) == 0 {
		return o, nil
	}
	next := o
	var bad error
	err := r.write(ctx, func(tx *sql.Tx) error {
		last, refused, err := queueChain(ctx, tx, o.After, mails)
		if err != nil {
			return err
		}
		bad = refused
		next.After, next.Then = last, slices.Clone(o.Then)
		for _, m := range mails {
			next.Then = append(next.Then, m.Body)
		}
		row, ok, err := reloadOf(tx.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
		if err != nil || !ok || row.At != o.At {
			return err
		}
		next.Behind = row.Behind
		return putReload(ctx, tx, chatID, next)
	})
	if err != nil {
		return o, fmt.Errorf("queue the messages of the reload of chat %s: %w", chatID, err)
	}
	r.ring(ctx, mails[0].To.ChatID)
	return next, bad
}

// flying runs change under the write lock on the chat's order and its restart
// in flight, if that is the one asked at.
func (r *Registry) flying(ctx context.Context, chatID string, at int64, change func(tx *sql.Tx, row, flying *ReloadOrder) (bool, error)) (done bool, _ error) {
	err := r.write(ctx, func(tx *sql.Tx) error {
		o, ok, err := reloadOf(tx.QueryRowContext(ctx, "SELECT body FROM reload WHERE chat_id = ?", chatID))
		if err != nil || !ok {
			return err
		}
		if flying := o.inFlight(); flying != nil && flying.At == at {
			done, err = change(tx, &o, flying)
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("the restart in flight of chat %s: %w", chatID, err)
	}
	return done, nil
}

// HalfReload is the reload --new that stopped halfway for chatID, the chat it
// replaces or the one it made; replaced is the former, "" when there is none.
func (r *Registry) HalfReload(ctx context.Context, chatID string) (replaced string, o ReloadOrder, err error) {
	var body string
	err = r.db.QueryRowContext(ctx, `SELECT chat_id, body FROM reload WHERE json_extract(body, '$.half') AND (chat_id = ? OR json_extract(body, '$.new') = ?)
		ORDER BY chat_id = ? DESC, json_extract(body, '$.at') DESC LIMIT 1`, chatID, chatID, chatID).Scan(&replaced, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", o, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(body), &o)
	}
	if err != nil {
		return "", o, fmt.Errorf("read the unfinished reload of chat %s: %w", chatID, err)
	}
	return replaced, o, nil
}

func putReload(ctx context.Context, tx *sql.Tx, chatID string, o ReloadOrder) error {
	body, err := json.Marshal(o)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO reload (chat_id, body) VALUES (?, ?) ON CONFLICT (chat_id) DO UPDATE SET body = excluded.body", chatID, string(body))
	return err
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
