package registry

import (
	"context"
	"fmt"

	"github.com/rezzminator/crosschat/internal/proc"
)

// ClaimLease is how long a claim may stay undelivered before Reap releases it.
const ClaimLease = 30_000 // ms

// Reap (rule 9) leaves a headless chat running, only freeing a runner slot
// whose process is gone. It closes every other running chat whose host process is gone (or is a later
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
		if c.Hosting == HostingHeadless {
			if err := r.reapRunner(ctx, c); err != nil {
				return fmt.Errorf("reap: %w", err)
			}
			continue
		}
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

// reapRunner frees a headless chat's dead runner; a chat it left busy turns
// idle with last_error "turn process died".
func (r *Registry) reapRunner(ctx context.Context, c Chat) error {
	if c.RunnerPID == 0 || proc.Alive(c.RunnerPID, c.RunnerStart) {
		return nil
	}
	ms := clock().UnixMilli()
	if _, err := r.db.ExecContext(ctx, `UPDATE chat SET runner_pid = 0, runner_start = '',
last_error = CASE WHEN state = 'busy' THEN 'turn process died' ELSE last_error END,
last_error_at = CASE WHEN state = 'busy' THEN ? ELSE last_error_at END,
state = CASE WHEN state = 'busy' THEN 'idle' ELSE state END, updated_at = ?
WHERE chat_id = ? AND runner_pid = ? AND runner_start = ?`, ms, ms, c.ChatID, c.RunnerPID, c.RunnerStart); err != nil {
		return fmt.Errorf("free the dead runner of chat %s: %w", c.ChatID, err)
	}
	return nil
}
