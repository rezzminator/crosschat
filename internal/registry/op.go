package registry

import (
	"context"

	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

// Op is one row of the op table: work that must run inside the chat's own
// process, claimed and performed by that chat's waker.
type Op struct {
	ID        int64
	ChatID    string
	Kind      string // interrupt | rename | stop | select | retune
	Arg       string
	CreatedAt int64
	ClaimedAt int64
	DoneAt    int64
	Error     string
}

// OpKinds are the ops a waker performs.
var OpKinds = []string{"interrupt", "rename", "stop", "select", "retune"}

// askTimeout is how long Ask waits for the chat's waker.
var askTimeout = 10 * time.Second

const opColumns = "op_id, chat_id, kind, arg, created_at, claimed_at, done_at, error"

// Ask stores an op for chatID and waits until its waker finished it; the
// op's own error is returned as the error. An op no waker claimed within
// askTimeout is withdrawn and named as not answered. A claimed stop is done
// once the chat's process is gone: it took its waker with it.
func (r *Registry) Ask(ctx context.Context, chatID, kind, arg string) error {
	known := false
	for _, k := range OpKinds {
		known = known || k == kind
	}
	if !known {
		return fmt.Errorf("op: unknown kind %q", kind)
	}
	// read before the op exists: the ending chat's hooks may clear it
	var pid int
	var start string
	if kind == "stop" {
		if err := r.db.QueryRowContext(ctx, "SELECT host_pid, host_start FROM chat WHERE chat_id = ?", chatID).Scan(&pid, &start); err != nil {
			return fmt.Errorf("op %s for chat %s: %w", kind, chatID, err)
		}
	}
	// The op's own statements run past the caller's cancel: one cut short would leave the op unwithdrawn, for a
	// later waker to perform. The wait below sees the cancel.
	quiet := context.WithoutCancel(ctx)
	res, err := r.db.ExecContext(quiet, "INSERT INTO op(chat_id, kind, arg, created_at) VALUES (?, ?, ?, ?)", chatID, kind, arg, clock().UnixMilli())
	if err != nil {
		return fmt.Errorf("op %s for chat %s: %w", kind, chatID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("op %s for chat %s: %w", kind, chatID, err)
	}
	r.ring(quiet, chatID)
	deadline := time.Now().Add(askTimeout)
	for {
		var done int64
		var claimed int64
		var opErr string
		if err := r.db.QueryRowContext(quiet, "SELECT done_at, claimed_at, error FROM op WHERE op_id = ?", id).Scan(&done, &claimed, &opErr); err != nil {
			return fmt.Errorf("op %s for chat %s: %w", kind, chatID, err)
		}
		if done > 0 {
			if opErr != "" {
				return errors.New(opErr)
			}
			return nil
		}
		if claimed > 0 && pid > 0 && !proc.Alive(pid, start) {
			// done_at = 0: an answer the waker stored meanwhile stands
			if _, err := r.db.ExecContext(quiet, "UPDATE op SET done_at = ? WHERE op_id = ? AND done_at = 0", clock().UnixMilli(), id); err != nil {
				return fmt.Errorf("op %s for chat %s: %w", kind, chatID, err)
			}
			continue
		}
		if !time.Now().Before(deadline) {
			if claimed == 0 {
				withdrawn, err := r.withdrawOp(ctx, id)
				if err != nil {
					return err
				}
				if withdrawn {
					return fmt.Errorf("op %s: the waker of chat %s did not answer in %s", kind, chatID, askTimeout)
				}
			}
			return fmt.Errorf("op %s: the waker of chat %s took it but did not finish in %s", kind, chatID, askTimeout)
		}
		select {
		case <-ctx.Done():
			// An op left unclaimed would run when a waker next starts, long
			// after its caller gave up on it.
			if _, err := r.withdrawOp(ctx, id); err != nil {
				return errors.Join(ctx.Err(), err)
			}
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// withdrawOp ends op id unless a waker claimed it first, reporting whether
// it did; it runs past a cancelled ctx.
func (r *Registry) withdrawOp(ctx context.Context, id int64) (bool, error) {
	res, err := r.db.ExecContext(context.WithoutCancel(ctx), "UPDATE op SET done_at = ?, error = 'withdrawn: no waker answered' WHERE op_id = ? AND claimed_at = 0", clock().UnixMilli(), id)
	if err != nil {
		return false, fmt.Errorf("withdraw op %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("withdraw op %d: %w", id, err)
	}
	return n == 1, nil
}

// ClaimOps claims every unclaimed op of chatIDs, oldest first: one statement.
// With none it only reads, taking no write lock.
func (r *Registry) ClaimOps(ctx context.Context, chatIDs []string) ([]Op, error) {
	if len(chatIDs) == 0 {
		return nil, nil
	}
	args := []any{clock().UnixMilli()}
	for _, id := range chatIDs {
		args = append(args, id)
	}
	waiting := "claimed_at = 0 AND done_at = 0 AND chat_id IN (?" + strings.Repeat(", ?", len(chatIDs)-1) + ")"
	var some bool
	if err := r.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM op WHERE "+waiting+")", args[1:]...).Scan(&some); err != nil {
		return nil, fmt.Errorf("claim ops: %w", err)
	}
	if !some {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, "UPDATE op SET claimed_at = ? WHERE "+waiting+" RETURNING "+opColumns, args...)
	if err != nil {
		return nil, fmt.Errorf("claim ops: %w", err)
	}
	defer rows.Close()
	var out []Op
	for rows.Next() {
		var o Op
		if err := rows.Scan(&o.ID, &o.ChatID, &o.Kind, &o.Arg, &o.CreatedAt, &o.ClaimedAt, &o.DoneAt, &o.Error); err != nil {
			return nil, fmt.Errorf("claim ops: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim ops: %w", err)
	}
	slices.SortFunc(out, func(a, b Op) int { return int(a.ID - b.ID) })
	return out, nil
}

// FinishOp marks an op done, storing opErr's text when it failed.
func (r *Registry) FinishOp(ctx context.Context, id int64, opErr error) error {
	text := ""
	if opErr != nil {
		text = opErr.Error()
		if text == "" {
			text = "failed"
		}
	}
	if _, err := r.db.ExecContext(ctx, "UPDATE op SET done_at = ?, error = ? WHERE op_id = ?", clock().UnixMilli(), text, id); err != nil {
		return fmt.Errorf("finish op %d: %w", id, err)
	}
	return nil
}
