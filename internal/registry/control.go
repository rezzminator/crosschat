package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/rezzminator/crosschat/internal/proc"
)

// Mint is rule 8's first half: it stores a chat crosschat is about to start,
// before its engine names a session. The row is idle, origin "created", its
// session "pending:{chat id}" until the engine process's first Start or
// Prompt carries Event.ChatID. Mint fills ChatID when empty.
func (r *Registry) Mint(ctx context.Context, c Chat) (Chat, error) {
	if !isEngine(c.Engine) {
		return Chat{}, fmt.Errorf("mint: unknown engine %q", c.Engine)
	}
	if c.ChatID == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return Chat{}, fmt.Errorf("mint chat id: %w", err)
		}
		c.ChatID = id.String()
	}
	if c.Hosting == "" {
		c.Hosting = HostingPane
	}
	if c.Hosting != HostingPane && c.Hosting != HostingHeadless {
		return Chat{}, fmt.Errorf("mint: unknown hosting %q", c.Hosting)
	}
	c.Name = CleanName(c.Name)
	if c.Name != "" {
		c.NameSource = "user"
	}
	ms := clock().UnixMilli()
	c.SessionID = PendingSession(c.ChatID)
	c.Origin = "created"
	c.State = StateIdle
	c.BornAt, c.UpdatedAt = ms, ms
	err := r.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO chat(chat_id, engine, session_id, origin, state, born_at, updated_at, home, name, name_source, directory, model, effort, hosting, terminal, launch, parent_chat, space) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			c.ChatID, c.Engine, c.SessionID, c.Origin, c.State, ms, ms, c.Home, c.Name, c.NameSource, c.Directory, c.Model, c.Effort, c.Hosting, c.Terminal, c.Launch, c.ParentChat, c.Space); err != nil {
			return fmt.Errorf("mint chat: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO session(engine, session_id, chat_id, source, started_at) VALUES (?, ?, ?, 'created', ?)", c.Engine, c.SessionID, c.ChatID, ms); err != nil {
			return fmt.Errorf("mint chat session: %w", err)
		}
		return nil
	})
	if err != nil {
		return Chat{}, err
	}
	return c, nil
}

// Patch is the columns crosschat itself owns on a chat; a nil field is left
// as it is.
type Patch struct {
	Hosting, Terminal, Launch, Space, ParentChat, Model, Effort, Directory, Home *string
	KillAt                                                                       *int64
	KilledAt                                                                     *int64 // hidden from ls, 0 shown
	// Host is the process the chat's engine is about to be: one that never begins a session is then reaped as lost.
	Host *proc.Process
	// HostGone is the pid of a host crosschat replaced: while it is still the
	// recorded one, the chat has no host until its new process's first event.
	HostGone int
}

// Set writes crosschat's own columns of one chat: how it is hosted and
// launched, where it shows, a pending kill. Engine facts go through Record.
func (r *Registry) Set(ctx context.Context, chatID string, p Patch) (Chat, error) {
	var sets []string
	var args []any
	for _, f := range []struct {
		col string
		v   *string
	}{{"hosting", p.Hosting}, {"terminal", p.Terminal}, {"launch", p.Launch}, {"space", p.Space}, {"parent_chat", p.ParentChat}, {"model", p.Model}, {"effort", p.Effort}, {"directory", p.Directory}, {"home", p.Home}} {
		if f.v != nil {
			sets = append(sets, f.col+" = ?")
			args = append(args, *f.v)
		}
	}
	if p.Hosting != nil && *p.Hosting != HostingPane && *p.Hosting != HostingHeadless {
		return Chat{}, fmt.Errorf("set chat %s: unknown hosting %q", chatID, *p.Hosting)
	}
	if p.KillAt != nil {
		sets = append(sets, "kill_at = ?")
		args = append(args, *p.KillAt)
	}
	if p.KilledAt != nil {
		sets = append(sets, "killed_at = ?")
		args = append(args, *p.KilledAt)
	}
	if p.Host != nil {
		sets = append(sets, "host_pid = ?", "host_start = ?")
		args = append(args, p.Host.PID, p.Host.Start)
	}
	if p.HostGone != 0 {
		// every right-hand side reads the row as it was before the update
		sets = append(sets, "host_start = CASE host_pid WHEN ? THEN '' ELSE host_start END", "host_pid = CASE host_pid WHEN ? THEN 0 ELSE host_pid END")
		args = append(args, p.HostGone, p.HostGone)
	}
	ms := clock().UnixMilli()
	args = append(args, ms, chatID)
	c, err := scanChat(r.db.QueryRowContext(ctx, "UPDATE chat SET "+strings.Join(append(sets, "updated_at = ?"), ", ")+" WHERE chat_id = ? RETURNING "+chatColumns, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, fmt.Errorf("set chat %s: %w", chatID, ErrNoChat)
	}
	if err != nil {
		return Chat{}, fmt.Errorf("set chat %s: %w", chatID, err)
	}
	return c, nil
}

// ClaimKill clears a pending kill and returns the chat with true when there
// was one: the finisher's claim and unkill's, one statement, so an unkill
// between the request and the finisher wins.
func (r *Registry) ClaimKill(ctx context.Context, chatID string) (Chat, bool, error) {
	c, err := scanChat(r.db.QueryRowContext(ctx, "UPDATE chat SET kill_at = 0 WHERE chat_id = ? AND kill_at > 0 RETURNING "+chatColumns, chatID))
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, false, nil
	}
	if err != nil {
		return Chat{}, false, fmt.Errorf("claim the kill of chat %s: %w", chatID, err)
	}
	return c, true, nil
}

// ClaimRunner makes pid (started at start) the headless turn runner of the
// chat, unless a live runner holds it.
func (r *Registry) ClaimRunner(ctx context.Context, chatID string, pid int, start string) (bool, error) {
	won := false
	err := r.write(ctx, func(tx *sql.Tx) error {
		var held int
		var heldStart string
		if err := tx.QueryRowContext(ctx, "SELECT runner_pid, runner_start FROM chat WHERE chat_id = ?", chatID).Scan(&held, &heldStart); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNoChat
			}
			return err
		}
		if held != 0 && (held != pid || heldStart != start) && proc.Alive(held, heldStart) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE chat SET runner_pid = ?, runner_start = ? WHERE chat_id = ?", pid, start, chatID); err != nil {
			return err
		}
		won = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("claim the runner of chat %s: %w", chatID, err)
	}
	return won, nil
}

// ReleaseRunner frees the chat's runner slot when pid still holds it.
func (r *Registry) ReleaseRunner(ctx context.Context, chatID string, pid int) error {
	if _, err := r.db.ExecContext(ctx, "UPDATE chat SET runner_pid = 0, runner_start = '' WHERE chat_id = ? AND runner_pid = ?", chatID, pid); err != nil {
		return fmt.Errorf("release the runner of chat %s: %w", chatID, err)
	}
	return nil
}

// Runnable lists, of chatIDs, the running headless chats that hold mail a
// turn could take and have no live runner: each needs worker "turn" started.
func (r *Registry) Runnable(ctx context.Context, chatIDs ...string) ([]Chat, error) {
	if len(chatIDs) == 0 {
		return nil, nil
	}
	args := []any{}
	for _, id := range chatIDs {
		args = append(args, id)
	}
	cs, err := r.query(ctx, "runnable chats", "SELECT "+chatColumns+" FROM chat WHERE hosting = 'headless' AND state != 'ended' AND chat_id IN (?"+strings.Repeat(", ?", len(chatIDs)-1)+") AND EXISTS (SELECT 1 FROM message m WHERE m.to_chat = chat.chat_id AND m.delivered_at = 0 AND m.claimed_at = 0 AND "+afterSettled("m")+")", args...)
	if err != nil {
		return nil, err
	}
	var out []Chat
	for _, c := range cs {
		if c.RunnerPID == 0 || !proc.Alive(c.RunnerPID, c.RunnerStart) {
			out = append(out, c)
		}
	}
	return out, nil
}

// wakeDue starts from the waiting mail, so only the chats holding it are read,
// never every ended chat.
var wakeDue = "chat_id IN (SELECT m.to_chat FROM message m WHERE m.wake = 1 AND m.delivered_at = 0 AND m.claimed_at = 0 AND m.attempts < " + strconv.Itoa(WakeAttempts) + " AND " + afterSettled("m") + ") AND state = 'ended' AND killed_at = 0"

// WakeDue lists, of chatIDs (none: every chat), the closed chats holding waking
// mail a turn could take, not killed and with no live runner: each needs worker
// "turn" started.
func (r *Registry) WakeDue(ctx context.Context, chatIDs ...string) ([]Chat, error) {
	where := wakeDue
	args := []any{}
	for _, id := range chatIDs {
		args = append(args, id)
	}
	if len(chatIDs) > 0 {
		where += " AND chat_id IN (?" + strings.Repeat(", ?", len(chatIDs)-1) + ")"
	}
	cs, err := r.query(ctx, "chats to wake", "SELECT "+chatColumns+" FROM chat WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	var out []Chat
	for _, c := range cs {
		// This process holding the slot is the runner asking about itself.
		if c.RunnerPID == 0 || c.RunnerPID == os.Getpid() || !proc.Alive(c.RunnerPID, c.RunnerStart) {
			out = append(out, c)
		}
	}
	return out, nil
}
