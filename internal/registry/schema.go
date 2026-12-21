package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// SchemaVersion is the schema this binary writes.
const SchemaVersion = 1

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

// migrations[n] takes a database at schema n to n+1; schema 0 is an empty file.
var migrations = []string{schemaV1}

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

// migrate brings an older schema forward in one transaction and refuses a
// newer one, naming both numbers.
func (r *Registry) migrate(ctx context.Context) error {
	have, err := r.Schema(ctx)
	if err != nil {
		return err
	}
	if have > SchemaVersion {
		return fmt.Errorf("database schema %d is newer than this binary's schema %d; update crosschat", have, SchemaVersion)
	}
	if have == SchemaVersion {
		return nil
	}
	return r.write(ctx, func(tx *sql.Tx) error {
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
}
