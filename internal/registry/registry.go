// Package registry is crosschat's one SQLite database: every chat ever seen,
// the chain of engine sessions each chat has had, and the mailbox.
//
//   - Open, Registry, Close: this file; the database at its path, migrated.
//   - schema.go: the schema (version 3) and its migrations.
//   - chat.go: Chat, its columns and DisplayName.
//   - record.go: Event, Kind and Record, the one door every chat write goes through.
//   - reap.go: Reap, closing chats whose host process, or terminal when no process is known, is gone, freeing dead headless runners, releasing expired claims; ReapShared, the wakers' turn at it.
//   - lookup.go: reads by chat id, session id, name, host and state.
//   - mailbox.go: Message, Mail, Post, Send, Claim, Delivered, HandOver, Release, MailWaits, Unclaimed and the Message reader.
//   - control.go: Mint, Set, ClaimKill, ClaimRunner, ReleaseRunner, Runnable: crosschat's own columns.
//   - adapter.go: Load, Adapter, Unjoined: which engine processes have crosschat loaded.
//   - schedule.go: Schedule, AddSchedule, Schedules, RemoveSchedule, FireDue, NextDue.
//   - op.go: Op, Ask, ClaimOps, FinishOp: work run inside a chat's own process.
//   - bell.go: Bell, the signal that wakes the waker of a chat with something waiting; Quiet, whether one has nothing to do; Stamp, whether the database changed.
//   - unclaimedops.go: UnclaimedOps, the ops no waker took, for the doctor.
//   - interleaved.go: DeliveredBetween, the messages that reached a chat while an asker waited.
package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// Registry is an open database.
type Registry struct {
	db   *sql.DB
	path string
}

// uriPath escapes what SQLite's URI parser would read as syntax.
var uriPath = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// openRetry bounds how long Open retries a database another process is
// creating or migrating at the same moment.
const openRetry = 10 * time.Second

// Open opens (creating 0700/0600 when absent) and migrates the database at
// path. Every connection waits 5 s on a concurrent writer, runs in WAL mode,
// and opens its write transactions with BEGIN IMMEDIATE. A first open racing
// another process's (an engine starts its hooks and MCP child together) can
// get SQLITE_BUSY with no busy-handler wait, from the WAL switch or the
// migration; Open retries that for openRetry.
func Open(ctx context.Context, path string) (*Registry, error) {
	deadline := time.Now().Add(openRetry)
	for {
		r, err := openOnce(ctx, path)
		if err == nil || !busy(err) || !time.Now().Before(deadline) {
			return r, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// busy reports an SQLITE_BUSY or SQLITE_LOCKED result (primary codes 5 and 6).
func busy(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	code := e.Code() & 0xff
	return code == 5 || code == 6
}

// openOnce is one attempt of Open.
func openOnce(ctx context.Context, path string) (*Registry, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create state directory for %s: %w", path, err)
	}
	// The WAL and shared-memory files hold message bodies and take the
	// umask's mode: the directory keeps them private.
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("protect state directory for %s: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	dsn := "file:" + uriPath.Replace(path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return nil, errors.Join(fmt.Errorf("open database %s: %w", path, err), db.Close())
	}
	if !strings.EqualFold(mode, "wal") {
		return nil, errors.Join(fmt.Errorf("open database %s: journal_mode is %q, want wal", path, mode), db.Close())
	}
	r := &Registry{db: db, path: path}
	if err := r.migrate(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("open database %s: %w", path, err), db.Close())
	}
	return r, nil
}

// Path is the database file.
func (r *Registry) Path() string { return r.path }

// Close closes the database.
func (r *Registry) Close() error { return r.db.Close() }

// write runs fn in one BEGIN IMMEDIATE transaction.
func (r *Registry) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
