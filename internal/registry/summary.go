package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Summary is chat chatID's kept summary if it was written from key.
func (r *Registry) Summary(ctx context.Context, chatID, key string) (string, bool, error) {
	var body string
	err := r.db.QueryRowContext(ctx, "SELECT body FROM summary WHERE chat_id = ? AND key = ?", chatID, key).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the summary of chat %s: %w", chatID, err)
	}
	return body, true, nil
}

// SetSummary keeps body as chat chatID's summary, written from key.
func (r *Registry) SetSummary(ctx context.Context, chatID, key, body string) error {
	return r.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO summary(chat_id, key, body) VALUES (?, ?, ?) ON CONFLICT(chat_id) DO UPDATE SET key = excluded.key, body = excluded.body", chatID, key, body)
		if err != nil {
			return fmt.Errorf("keep the summary of chat %s: %w", chatID, err)
		}
		return nil
	})
}
