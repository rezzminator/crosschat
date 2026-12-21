package registry

import (
	"context"
	"fmt"

	"github.com/rezzminator/crosschat/internal/proc"
)

// ClaimLease is how long a claim may stay undelivered before Reap releases it.
const ClaimLease = 30_000 // ms

// Reap closes every running chat whose host process is gone (or is a later
// process reusing its pid) as ended, reason lost, and releases every claim
// older than ClaimLease that was never delivered. A chat with no recorded host
// is left as it is: nothing says it is gone. Cost: one process check per
// running chat.
func (r *Registry) Reap(ctx context.Context) error {
	running, err := r.Running(ctx)
	if err != nil {
		return fmt.Errorf("reap: %w", err)
	}
	for _, c := range running {
		if c.HostPID == 0 || proc.Alive(c.HostPID, c.HostStart) {
			continue
		}
		ms := clock().UnixMilli()
		if _, err := r.db.ExecContext(ctx, "UPDATE chat SET state = 'ended', ended_at = ?, end_reason = 'lost', updated_at = ? WHERE chat_id = ? AND state != 'ended' AND host_pid = ? AND host_start = ?", ms, ms, c.ChatID, c.HostPID, c.HostStart); err != nil {
			return fmt.Errorf("reap chat %s: %w", c.ChatID, err)
		}
	}
	ms := clock().UnixMilli()
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET claimed_at = 0, claimed_by = '', failed_reason = 'claim expired undelivered' WHERE delivered_at = 0 AND claimed_at > 0 AND claimed_at < ?", ms-ClaimLease); err != nil {
		return fmt.Errorf("reap: release expired claims: %w", err)
	}
	return nil
}
