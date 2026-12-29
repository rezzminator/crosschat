package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/rezzminator/crosschat/internal/proc"
)

// Load records self as the adapter process of the engine process host: the
// one that delivers its chats' mail. A dead host's row goes with it.
func (r *Registry) Load(ctx context.Context, engine string, host, self proc.Process) error {
	old, err := r.db.QueryContext(ctx, "SELECT engine, host_pid, host_start FROM adapter")
	if err != nil {
		return fmt.Errorf("record the adapter of %s process %d: %w", engine, host.PID, err)
	}
	type key struct {
		engine string
		host   proc.Process
	}
	var gone []key
	for old.Next() {
		var k key
		if err := old.Scan(&k.engine, &k.host.PID, &k.host.Start); err != nil {
			old.Close()
			return fmt.Errorf("record the adapter of %s process %d: %w", engine, host.PID, err)
		}
		if !proc.Alive(k.host.PID, k.host.Start) {
			gone = append(gone, k)
		}
	}
	old.Close()
	if err := old.Err(); err != nil {
		return fmt.Errorf("record the adapter of %s process %d: %w", engine, host.PID, err)
	}
	for _, k := range gone {
		if _, err := r.db.ExecContext(ctx, "DELETE FROM adapter WHERE engine = ? AND host_pid = ? AND host_start = ?", k.engine, k.host.PID, k.host.Start); err != nil {
			return fmt.Errorf("drop the adapter of a dead host: %w", err)
		}
	}
	if _, err := r.db.ExecContext(ctx, "INSERT INTO adapter(engine, host_pid, host_start, pid, start) VALUES (?, ?, ?, ?, ?) ON CONFLICT DO UPDATE SET pid = excluded.pid, start = excluded.start", engine, host.PID, host.Start, self.PID, self.Start); err != nil {
		return fmt.Errorf("record the adapter of %s process %d: %w", engine, host.PID, err)
	}
	return nil
}

// Adapter is the live adapter process of the engine process host; zero when
// it has none.
func (r *Registry) Adapter(ctx context.Context, engine string, host proc.Process) (proc.Process, error) {
	var self proc.Process
	err := r.db.QueryRowContext(ctx, "SELECT pid, start FROM adapter WHERE engine = ? AND host_pid = ? AND host_start = ?", engine, host.PID, host.Start).Scan(&self.PID, &self.Start)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return proc.Process{}, nil
	case err != nil:
		return proc.Process{}, fmt.Errorf("read the adapter of %s process %d: %w", engine, host.PID, err)
	case !proc.Alive(self.PID, self.Start):
		return proc.Process{}, nil
	}
	return self, nil
}

// Unjoined reports whether c runs on a screen in a process that never loaded
// crosschat: nothing in it takes the chat's mail.
func (r *Registry) Unjoined(ctx context.Context, c Chat) (bool, error) {
	if !c.Running() || c.Hosting != HostingPane || c.HostPID == 0 {
		return false, nil
	}
	a, err := r.Adapter(ctx, c.Engine, proc.Process{PID: c.HostPID, Start: c.HostStart})
	return err == nil && a.PID == 0, err
}
