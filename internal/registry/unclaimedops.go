package registry

import (
	"context"
	"fmt"
)

// UnclaimedOps lists the ops no waker claimed within olderThanMs: a chat
// whose process takes no ops, named by the op it left waiting.
func (r *Registry) UnclaimedOps(ctx context.Context, olderThanMs int64) ([]Op, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+opColumns+" FROM op WHERE claimed_at = 0 AND done_at = 0 AND created_at < ? ORDER BY op_id", clock().UnixMilli()-olderThanMs)
	if err != nil {
		return nil, fmt.Errorf("list unclaimed ops: %w", err)
	}
	defer rows.Close()
	var out []Op
	for rows.Next() {
		var o Op
		if err := rows.Scan(&o.ID, &o.ChatID, &o.Kind, &o.Arg, &o.CreatedAt, &o.ClaimedAt, &o.DoneAt, &o.Error); err != nil {
			return nil, fmt.Errorf("list unclaimed ops: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list unclaimed ops: %w", err)
	}
	return out, nil
}
