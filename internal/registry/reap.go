package registry

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// TerminalFor is the terminal door every pane is reached through; tests replace it.
var TerminalFor = terminal.For

// terminalLimit bounds Reap's look at one terminal, so a hung server holds no reader up.
const terminalLimit = 5 * time.Second

// ClaimLease is how long a claim may stay undelivered before Reap releases it.
const ClaimLease = 30_000 // ms

// Reap is ReapHosts, and closes as lost too every running pane chat with no
// recorded host whose recorded terminal is gone: its engine ended before it
// reported a session, so no process says so. One whose terminal still stands (a
// chat starting, or held at a login or trust screen), cannot be asked or is not
// recorded is left as it is. A server that fails to answer is asked once a pass,
// so a hung one holds a reader for one terminalLimit. Cost: ReapHosts', a second
// list of the running chats, and one look at the terminal of each with no host.
func (r *Registry) Reap(ctx context.Context) error {
	if err := r.ReapHosts(ctx); err != nil {
		return err
	}
	running, err := r.Running(ctx)
	if err != nil {
		return fmt.Errorf("reap: %w", err)
	}
	silent := map[string]bool{} // by server: a ref is {backend}:{server}:{pane}
	for _, c := range running {
		if c.Hosting == HostingHeadless || c.HostPID != 0 || c.Terminal == "" {
			continue
		}
		server := c.Terminal[:strings.LastIndex(c.Terminal, ":")+1]
		if silent[server] {
			continue
		}
		alive, err := terminalAlive(ctx, terminal.Ref(c.Terminal))
		if err != nil {
			jsonlog.Error("registry", "a chat with no process is left running: its terminal could not be asked", "chat", c.ChatID, "terminal", c.Terminal, "error", err.Error())
			silent[server] = true
			continue
		}
		if alive {
			continue
		}
		ms := clock().UnixMilli()
		if _, err := r.db.ExecContext(ctx, "UPDATE chat SET state = 'ended', ended_at = ?, end_reason = 'lost', updated_at = ? WHERE chat_id = ? AND state != 'ended' AND host_pid = 0 AND terminal = ?", ms, ms, c.ChatID, c.Terminal); err != nil {
			return fmt.Errorf("reap chat %s: %w", c.ChatID, err)
		}
	}
	return nil
}

func terminalAlive(ctx context.Context, ref terminal.Ref) (bool, error) {
	b, err := TerminalFor(ref, proc.Process{})
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, terminalLimit)
	defer cancel()
	return b.Alive(ctx, ref)
}

// ReapHosts (rule 9) leaves a headless chat running, only freeing a runner slot
// whose process is gone. It closes every other running chat whose host process is gone (or is a later
// process reusing its pid) as ended, reason lost, and releases every claim
// older than ClaimLease that was never delivered. It asks no terminal, so every
// waker can run it each second. Cost: one process check per running chat.
func (r *Registry) ReapHosts(ctx context.Context) error {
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
