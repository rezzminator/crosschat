package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// SchemaVersion is the schema this binary writes.
const SchemaVersion = 6

const schemaV1 = `
CREATE TABLE chat (
  chat_id         TEXT PRIMARY KEY,
  engine          TEXT NOT NULL CHECK (engine IN ('claude','codex','opencode')),
  session_id      TEXT NOT NULL,
  home            TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL DEFAULT '',
  name_source     TEXT NOT NULL DEFAULT '',
  directory       TEXT NOT NULL DEFAULT '',
  transcript_path TEXT NOT NULL DEFAULT '',
  model           TEXT NOT NULL DEFAULT '',
  effort          TEXT NOT NULL DEFAULT '',
  origin          TEXT NOT NULL,
  host_pid        INTEGER NOT NULL DEFAULT 0,
  host_start      TEXT NOT NULL DEFAULT '',
  wake            TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL CHECK (state IN ('idle','busy','waiting','ended')),
  prompt_count    INTEGER NOT NULL DEFAULT 0,
  last_prompt     TEXT NOT NULL DEFAULT '',
  last_prompt_at  INTEGER NOT NULL DEFAULT 0,
  last_answer     TEXT NOT NULL DEFAULT '',
  last_answer_at  INTEGER NOT NULL DEFAULT 0,
  born_at         INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  ended_at        INTEGER NOT NULL DEFAULT 0,
  end_reason      TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX chat_session ON chat(engine, session_id);
CREATE INDEX chat_running ON chat(host_pid) WHERE state != 'ended';
CREATE INDEX chat_name ON chat(name COLLATE NOCASE);

CREATE TABLE session (
  engine              TEXT NOT NULL,
  session_id          TEXT NOT NULL,
  chat_id             TEXT NOT NULL REFERENCES chat(chat_id),
  previous_session_id TEXT NOT NULL DEFAULT '',
  source              TEXT NOT NULL DEFAULT '',
  started_at          INTEGER NOT NULL,
  PRIMARY KEY (engine, session_id)
);

CREATE TABLE message (
  message_id    INTEGER PRIMARY KEY AUTOINCREMENT,
  to_chat       TEXT NOT NULL REFERENCES chat(chat_id),
  from_chat     TEXT NOT NULL DEFAULT '',
  from_label    TEXT NOT NULL DEFAULT '',
  body          TEXT NOT NULL,
  awaits_answer INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  claimed_at    INTEGER NOT NULL DEFAULT 0,
  claimed_by    TEXT NOT NULL DEFAULT '',
  attempts      INTEGER NOT NULL DEFAULT 0,
  delivered_at  INTEGER NOT NULL DEFAULT 0,
  failed_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX message_pending ON message(to_chat) WHERE delivered_at = 0;

CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// schemaV2 adds hosting, terminals, launch specs, forks, spaces, waiting
// and error facts, pending kills and headless runners to chat; ordering,
// interrupt and schedule origin to message; the schedule and op tables.
const schemaV2 = `
ALTER TABLE chat ADD COLUMN hosting       TEXT NOT NULL DEFAULT 'pane';
ALTER TABLE chat ADD COLUMN terminal      TEXT NOT NULL DEFAULT '';
ALTER TABLE chat ADD COLUMN launch        TEXT NOT NULL DEFAULT '';
ALTER TABLE chat ADD COLUMN parent_chat   TEXT NOT NULL DEFAULT '';
ALTER TABLE chat ADD COLUMN space         TEXT NOT NULL DEFAULT '';
ALTER TABLE chat ADD COLUMN waiting_for   TEXT NOT NULL DEFAULT '';
ALTER TABLE chat ADD COLUMN last_error    TEXT NOT NULL DEFAULT '';
ALTER TABLE chat ADD COLUMN last_error_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat ADD COLUMN kill_at       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat ADD COLUMN runner_pid    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat ADD COLUMN runner_start  TEXT NOT NULL DEFAULT '';

ALTER TABLE message ADD COLUMN after_id    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE message ADD COLUMN interrupt   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE message ADD COLUMN schedule_id INTEGER NOT NULL DEFAULT 0;

CREATE TABLE schedule (
  schedule_id INTEGER PRIMARY KEY AUTOINCREMENT,
  to_chat     TEXT NOT NULL REFERENCES chat(chat_id),
  from_chat   TEXT NOT NULL DEFAULT '',
  body        TEXT NOT NULL,
  next_at     INTEGER NOT NULL,
  every_ms    INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL
);
CREATE INDEX schedule_due ON schedule(next_at);

CREATE TABLE op (
  op_id      INTEGER PRIMARY KEY AUTOINCREMENT,
  chat_id    TEXT NOT NULL REFERENCES chat(chat_id),
  kind       TEXT NOT NULL,
  arg        TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  claimed_at INTEGER NOT NULL DEFAULT 0,
  done_at    INTEGER NOT NULL DEFAULT 0,
  error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX op_pending ON op(chat_id) WHERE done_at = 0;
`

// schemaV3 adds a hidden chat's kill time and the adapter process each engine
// process has loaded: without one, nothing delivers its chats' mail.
const schemaV3 = `
ALTER TABLE chat ADD COLUMN killed_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE adapter (
  engine     TEXT NOT NULL,
  host_pid   INTEGER NOT NULL,
  host_start TEXT NOT NULL,
  pid        INTEGER NOT NULL,
  start      TEXT NOT NULL,
  PRIMARY KEY (engine, host_pid, host_start)
);
`

// schemaV4 marks the mail and schedules that run a headless turn of a closed
// chat instead of waiting until it is resumed.
const schemaV4 = `
ALTER TABLE message ADD COLUMN wake INTEGER NOT NULL DEFAULT 0;
ALTER TABLE schedule ADD COLUMN wake INTEGER NOT NULL DEFAULT 0;
`

// schemaV5 adds a table nothing reads or writes any more: it kept model-written
// summaries, and stays until a later schema drops it.
const schemaV5 = `
CREATE TABLE summary (
  chat_id TEXT PRIMARY KEY REFERENCES chat(chat_id),
  key     TEXT NOT NULL,
  body    TEXT NOT NULL
);
`

// schemaV6 lets a chat run on omp. The engine names stand in a CHECK, which
// SQLite changes only in the stored text of the table: no row is touched, and
// the table made and dropped tells every open connection to read that text anew.
const schemaV6 = `
PRAGMA writable_schema = ON;
UPDATE sqlite_master SET sql = replace(sql, '(''claude'',''codex'',''opencode'')', '(''claude'',''codex'',''opencode'',''omp'')') WHERE type = 'table' AND name = 'chat';
CREATE TABLE schema_moved (x);
DROP TABLE schema_moved;
PRAGMA writable_schema = RESET;
`

// migrations[n] takes a database at schema n to n+1; schema 0 is an empty file.
var migrations = []string{schemaV1, schemaV2, schemaV3, schemaV4, schemaV5, schemaV6}

// additions are what an older binary can ignore, so they are made on open
// without moving SchemaVersion and a process of that binary keeps working.
// chat_killed serves the killed count, killed_at lying after a row's long texts.
// reload keeps the pane restart each chat waits for: the chat's row takes what
// it asks for only once the restart happened, so until then every reader finds
// the running process where it is.
const additions = `
CREATE INDEX IF NOT EXISTS chat_killed ON chat(killed_at) WHERE killed_at > 0;
CREATE TABLE IF NOT EXISTS reload (
  chat_id TEXT PRIMARY KEY REFERENCES chat(chat_id),
  body    TEXT NOT NULL
);
`

// Schema is the schema number the database holds (0 when empty).
func (r *Registry) Schema(ctx context.Context) (int, error) {
	return schemaOf(ctx, r.db)
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func schemaOf(ctx context.Context, q querier) (int, error) {
	var tables int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'meta'").Scan(&tables); err != nil {
		return 0, fmt.Errorf("read schema: %w", err)
	}
	if tables == 0 {
		return 0, nil
	}
	var value string
	err := q.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'schema'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read schema: meta holds no schema row")
	}
	if err != nil {
		return 0, fmt.Errorf("read schema: %w", err)
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("read schema: %q is not a number", value)
	}
	return n, nil
}

// add makes what the database lacks of additions; with all there it only reads.
func (r *Registry) add(ctx context.Context) error {
	if _, err := r.db.ExecContext(ctx, additions); err != nil {
		return fmt.Errorf("add to the database: %w", err)
	}
	return nil
}

// migrate brings an older schema forward in one transaction and refuses a
// newer one, naming both numbers; then it makes the missing additions.
func (r *Registry) migrate(ctx context.Context) error {
	have, err := r.Schema(ctx)
	if err != nil {
		return err
	}
	if have > SchemaVersion {
		return fmt.Errorf("database schema %d is newer than this binary's schema %d; update crosschat", have, SchemaVersion)
	}
	if have == SchemaVersion {
		return r.add(ctx)
	}
	err = r.write(ctx, func(tx *sql.Tx) error {
		// Read again under the write lock: a concurrent Open may have migrated.
		now, err := schemaOf(ctx, tx)
		if err != nil {
			return err
		}
		for n := now; n < SchemaVersion; n++ {
			if _, err := tx.ExecContext(ctx, migrations[n]); err != nil {
				return fmt.Errorf("migrate schema %d to %d: %w", n, n+1, err)
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('schema', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", strconv.Itoa(SchemaVersion)); err != nil {
			return fmt.Errorf("write schema number: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return r.add(ctx)
}
