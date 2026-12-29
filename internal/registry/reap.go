package registry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
// It outlasts the slowest delivery, 35 s for a busy Codex chat (interrupt,
// server, queue), and markLimit after it: released sooner, the message is
// claimed again and goes in twice. A dead waker's mail waits this long.
const ClaimLease = 90_000 // ms

// Reap is ReapHosts, and closes as lost too every running pane chat with no
// recorded host whose recorded terminal is gone: its engine ended before it
// reported a session, so no process says so. One whose terminal still stands (a
// chat starting, or held at a login or trust screen), cannot be asked or is not
// recorded is left as it is. A server that fails to answer is asked once a pass,
// so a hung one holds a reader for one terminalLimit. A chat it cannot write is
// named and the rest are still reaped. Cost: ReapHosts', a second
// list of the running chats, and one look at the terminal of each with no host.
func (r *Registry) Reap(ctx context.Context) error {
	errs := []error{r.ReapHosts(ctx)}
	running, err := r.Running(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("reap: %w", err))...)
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
			errs = append(errs, fmt.Errorf("reap chat %s: %w", c.ChatID, err))
		}
	}
	return errors.Join(errs...)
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
// older than ClaimLease that was never delivered. It asks no terminal. With
// nothing to end or release it only reads. A chat it cannot write is named and
// the rest are still reaped. Cost: one process check per running chat.
func (r *Registry) ReapHosts(ctx context.Context) error {
	running, err := r.processes(ctx)
	if err != nil {
		return fmt.Errorf("reap: %w", err)
	}
	var errs []error
	for _, c := range running {
		if c.Hosting == HostingHeadless {
			if err := r.reapRunner(ctx, c); err != nil {
				errs = append(errs, fmt.Errorf("reap: %w", err))
			}
			continue
		}
		if c.HostPID == 0 || proc.Alive(c.HostPID, c.HostStart) {
			continue
		}
		ms := clock().UnixMilli()
		if _, err := r.db.ExecContext(ctx, "UPDATE chat SET state = 'ended', ended_at = ?, end_reason = 'lost', updated_at = ? WHERE chat_id = ? AND state != 'ended' AND host_pid = ? AND host_start = ?", ms, ms, c.ChatID, c.HostPID, c.HostStart); err != nil {
			errs = append(errs, fmt.Errorf("reap chat %s: %w", c.ChatID, err))
		}
	}
	return errors.Join(append(errs, r.releaseExpired(ctx))...)
}

// releaseExpired gives back every claim older than ClaimLease that was never
// delivered; with none it only reads.
func (r *Registry) releaseExpired(ctx context.Context) error {
	const expired = "delivered_at = 0 AND claimed_at > 0 AND claimed_at < ?"
	before := clock().UnixMilli() - ClaimLease
	var some bool
	if err := r.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM message WHERE "+expired+")", before).Scan(&some); err != nil {
		return fmt.Errorf("reap: look for expired claims: %w", err)
	}
	if !some {
		return nil
	}
	if _, err := r.db.ExecContext(ctx, "UPDATE message SET claimed_at = 0, claimed_by = '', failed_reason = 'claim expired undelivered' WHERE "+expired, before); err != nil {
		return fmt.Errorf("reap: release expired claims: %w", err)
	}
	return nil
}

// reapShare is how long one waker's ReapShared serves every other's.
const reapShare = 4 * time.Second

// ReapShared is ReapHosts for the wakers, which would each check every chat's
// process: the first to look reapShare after the last one does it for all,
// marking it in a file beside the database. No waker is appointed, so none
// that is stopped or dies leaves the work undone.
func (r *Registry) ReapShared(ctx context.Context) error {
	mark := r.path + ".reaped"
	now := clock()
	info, err := os.Stat(mark)
	if err == nil {
		if age := now.Sub(info.ModTime()); age >= 0 && age < reapShare { // below zero: the clock was set back
			return nil
		}
		err = os.Chtimes(mark, now, now)
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = os.WriteFile(mark, nil, 0o600)
	}
	if err != nil { // unmarked, the next waker does it again
		err = fmt.Errorf("mark the reap: %w", err)
	}
	return errors.Join(err, r.ReapHosts(ctx))
}

// processes is every running chat with only what tells whether its host and
// its runner live.
func (r *Registry) processes(ctx context.Context) ([]Chat, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT chat_id, hosting, host_pid, host_start, runner_pid, runner_start FROM chat WHERE host_pid >= 0 AND state != 'ended'")
	if err != nil {
		return nil, fmt.Errorf("list the processes of the running chats: %w", err)
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		if err := rows.Scan(&c.ChatID, &c.Hosting, &c.HostPID, &c.HostStart, &c.RunnerPID, &c.RunnerStart); err != nil {
			return nil, fmt.Errorf("list the processes of the running chats: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the processes of the running chats: %w", err)
	}
	return out, nil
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
