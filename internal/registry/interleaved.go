package registry

import (
	"context"
	"fmt"
)

// DeliveredBetween lists the messages delivered to chatID after afterMs and
// no later than untilMs, except those in skip: what reached the chat while
// an asker waited on its own message.
func (r *Registry) DeliveredBetween(ctx context.Context, chatID string, afterMs, untilMs int64, skip ...int64) ([]Message, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+messageColumns+" FROM message WHERE to_chat = ? AND delivered_at > ? AND delivered_at <= ? ORDER BY message_id", chatID, afterMs, untilMs)
	if err != nil {
		return nil, fmt.Errorf("list messages delivered to chat %s: %w", chatID, err)
	}
	all, err := scanMessages(rows)
	if err != nil {
		return nil, fmt.Errorf("list messages delivered to chat %s: %w", chatID, err)
	}
	var out []Message
next:
	for _, m := range all {
		for _, id := range skip {
			if m.ID == id {
				continue next
			}
		}
		out = append(out, m)
	}
	return out, nil
}
