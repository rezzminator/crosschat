package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
)

// Bell is the signal that tells a waker one of its chats has something
// waiting. A process that does not listen for it, an older crosschat's waker
// too, ignores it by default on Linux and macOS alike; a waker woken by it for
// nothing (a terminal's resize sends it too) looks once and rests again.
const Bell = syscall.SIGWINCH

// ring wakes the waker of the running chat chatID; every write that leaves a
// waker something to do calls it after its commit. A bell nobody hears only
// costs time: the waker looks by itself too, so a failure is logged, never
// returned.
func (r *Registry) ring(ctx context.Context, chatID string) {
	var waker proc.Process
	err := r.db.QueryRowContext(ctx, "SELECT a.pid, a.start FROM chat c JOIN adapter a ON a.engine = c.engine AND a.host_pid = c.host_pid AND a.host_start = c.host_start WHERE c.chat_id = ? AND c.state != 'ended'", chatID).Scan(&waker.PID, &waker.Start)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		err = proc.Signal(waker.PID, waker.Start, Bell)
	}
	if err != nil && !errors.Is(err, proc.ErrNoProcess) {
		jsonlog.Error("registry", "waker not rung: the chat gets its mail at the waker's next look", "chat", chatID, "error", err.Error())
	}
}

// Quiet reports whether the waker of host's chats has nothing to do at now: no
// schedule is due, and none of those chats has an op or mail the wake path may
// take. It is one read, for the look a waker takes at rest.
func (r *Registry) Quiet(ctx context.Context, engine string, host proc.Process, now time.Time) (bool, error) {
	ms := now.UnixMilli()
	var busy bool
	if err := r.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schedule WHERE "+scheduleDue+`)
OR EXISTS (SELECT 1 FROM chat c WHERE c.host_pid = ? AND c.state != 'ended' AND c.engine = ? AND c.host_start = ? AND (
  EXISTS (SELECT 1 FROM op WHERE chat_id = c.chat_id AND done_at = 0 AND claimed_at = 0)
  OR EXISTS (SELECT 1 FROM message WHERE to_chat = c.chat_id AND delivered_at = 0 AND claimed_at = 0 AND attempts < ?)))`,
		ms, firedKeptMS-ms, host.PID, engine, host.Start, WakeAttempts).Scan(&busy); err != nil {
		return false, fmt.Errorf("look for work of %s host %d: %w", engine, host.PID, err)
	}
	return !busy, nil
}

// Stamp is the size and time of the database's files: two equal ones mean no
// process wrote to it in between.
type Stamp struct{ size, at, walSize, walAt int64 }

// Stamp reads the database's Stamp without opening it: two file lookups.
func (r *Registry) Stamp() (Stamp, error) {
	main, err := os.Stat(r.path)
	if err != nil {
		return Stamp{}, fmt.Errorf("look whether the database changed: %w", err)
	}
	s := Stamp{size: main.Size(), at: main.ModTime().UnixNano()}
	wal, err := os.Stat(r.path + "-wal")
	if errors.Is(err, fs.ErrNotExist) { // folded into the main file
		return s, nil
	}
	if err != nil {
		return Stamp{}, fmt.Errorf("look whether the database changed: %w", err)
	}
	s.walSize, s.walAt = wal.Size(), wal.ModTime().UnixNano()
	return s, nil
}
