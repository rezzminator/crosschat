package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrNoChat is returned for a chat id the registry does not hold.
var ErrNoChat = errors.New("no such chat")

// The lookups requirement 9 holds to an index; the query-plan test runs these
// exact statements.
const (
	querySessionChat = "SELECT chat_id FROM session WHERE engine = ? AND session_id = ?"
	// The IN list lets the (engine, session_id) primary key serve a lookup
	// that does not know the engine.
	queryAnySessionChat = "SELECT DISTINCT chat_id FROM session WHERE engine IN ('claude', 'codex', 'opencode', 'omp') AND session_id = ?"
	queryName           = "SELECT " + chatColumns + " FROM chat WHERE name = ? COLLATE NOCASE ORDER BY born_at"
	queryIDPrefix       = "SELECT " + chatColumns + " FROM chat WHERE chat_id >= ? AND chat_id < ? ORDER BY chat_id LIMIT 50"
	queryChat           = "SELECT " + chatColumns + " FROM chat WHERE chat_id = ?"
	// host_pid >= 0 holds for every row; it lets the partial index of running
	// chats serve the scan.
	queryRunning = "SELECT " + chatColumns + " FROM chat WHERE host_pid >= 0 AND state != 'ended' ORDER BY born_at"
	queryOnHost  = "SELECT " + chatColumns + " FROM chat WHERE host_pid = ? AND state != 'ended' AND engine = ? AND host_start = ? ORDER BY born_at"
	// Both read only the columns ahead of a row's long texts, or an index: an
	// ended chat's text is never paged in. No ORDER BY born_at, a late column.
	queryNamesakes   = "SELECT chat_id, state FROM chat WHERE name = ? COLLATE NOCASE"
	queryKilledCount = "SELECT count(*) FROM chat WHERE killed_at > 0"
)

// among narrows a chat query to the chats whose current session id is one of
// sessions; none narrows nothing. The engine list lets the (engine,
// session_id) index serve it.
func among(sessions []string) (string, []any) {
	if len(sessions) == 0 {
		return "", nil
	}
	args := make([]any, len(sessions))
	for i, id := range sessions {
		args[i] = id
	}
	return " AND engine IN ('claude', 'codex', 'opencode', 'omp') AND session_id IN (?" + strings.Repeat(", ?", len(sessions)-1) + ")", args
}

// Get reads one chat by id.
func (r *Registry) Get(ctx context.Context, chatID string) (Chat, error) {
	c, err := scanChat(r.db.QueryRowContext(ctx, queryChat, chatID))
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, fmt.Errorf("chat %s: %w", chatID, ErrNoChat)
	}
	if err != nil {
		return Chat{}, fmt.Errorf("read chat %s: %w", chatID, err)
	}
	return c, nil
}

// BySession is the chat holding sessionID of engine anywhere in its chain;
// found is false when none does.
func (r *Registry) BySession(ctx context.Context, engine, sessionID string) (Chat, bool, error) {
	var chatID string
	err := r.db.QueryRowContext(ctx, querySessionChat, engine, sessionID).Scan(&chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, false, nil
	}
	if err != nil {
		return Chat{}, false, fmt.Errorf("find %s session %s: %w", engine, sessionID, err)
	}
	c, err := r.Get(ctx, chatID)
	return c, err == nil, err
}

// ByAnySession lists the chats holding sessionID in their chain, any engine.
func (r *Registry) ByAnySession(ctx context.Context, sessionID string) ([]Chat, error) {
	rows, err := r.db.QueryContext(ctx, queryAnySessionChat, sessionID)
	if err != nil {
		return nil, fmt.Errorf("find session %s: %w", sessionID, err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("find session %s: %w", sessionID, err)
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("find session %s: %w", sessionID, err)
	}
	var out []Chat
	for _, id := range ids {
		c, err := r.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// ByName lists the chats whose stored name equals name, case-insensitively,
// any state, oldest first.
func (r *Registry) ByName(ctx context.Context, name string) ([]Chat, error) {
	return r.query(ctx, "find name "+strconv.Quote(name), queryName, name)
}

// ByIDPrefix lists up to 50 chats whose id starts with prefix.
func (r *Registry) ByIDPrefix(ctx context.Context, prefix string) ([]Chat, error) {
	// '~' sorts after every character a chat id holds (hex digits and '-').
	return r.query(ctx, "find chat id prefix "+prefix, queryIDPrefix, prefix, prefix+"~")
}

// Running lists every chat that has not ended, oldest first; with sessions,
// only those whose current session id is one of them.
func (r *Registry) Running(ctx context.Context, sessions ...string) ([]Chat, error) {
	narrow, args := among(sessions)
	return r.query(ctx, "list running chats", strings.Replace(queryRunning, " ORDER BY", narrow+" ORDER BY", 1), args...)
}

// OnHost lists the running chats of engine hosted by the process (pid, start).
func (r *Registry) OnHost(ctx context.Context, engine string, pid int, start string) ([]Chat, error) {
	return r.query(ctx, fmt.Sprintf("list the chats of %s host %d", engine, pid), queryOnHost, pid, engine, start)
}

// Hidden lists the ended chats a kill hid (hidden) or those none did, the
// latest ended first; with sessions, only those whose current session id is
// one of them.
func (r *Registry) Hidden(ctx context.Context, hidden bool, sessions ...string) ([]Chat, error) {
	narrow, args := among(sessions)
	return r.query(ctx, "list ended chats", hiddenQuery(narrow), append([]any{hidden}, args...)...)
}

func hiddenQuery(narrow string) string {
	return "SELECT " + chatColumns + " FROM chat WHERE state = 'ended' AND (killed_at > 0) = ?" + narrow + " ORDER BY ended_at DESC, born_at DESC"
}

// Namesakes lists the chats ByName does, in no order, each holding only its id
// and state.
func (r *Registry) Namesakes(ctx context.Context, name string) ([]Chat, error) {
	what := "find name " + strconv.Quote(name)
	rows, err := r.db.QueryContext(ctx, queryNamesakes, name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		if err := rows.Scan(&c.ChatID, &c.State); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// KilledCount is how many chats a kill hid.
func (r *Registry) KilledCount(ctx context.Context) (int, error) {
	var count int
	if err := r.db.QueryRowContext(ctx, queryKilledCount).Scan(&count); err != nil {
		return 0, fmt.Errorf("count the killed chats: %w", err)
	}
	return count, nil
}

// Ended lists up to limit ended chats, the latest ended first.
func (r *Registry) Ended(ctx context.Context, limit int) ([]Chat, error) {
	return r.query(ctx, "list ended chats", "SELECT "+chatColumns+" FROM chat WHERE state = 'ended' ORDER BY ended_at DESC, born_at DESC LIMIT ?", limit)
}

// LastEvent is the time (Unix ms) of the last captured event of engine; 0
// when none was ever captured.
func (r *Registry) LastEvent(ctx context.Context, engine string) (int64, error) {
	var value string
	err := r.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", lastEventKey(engine)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the last event of %s: %w", engine, err)
	}
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read the last event of %s: %q is not a time", engine, value)
	}
	return ms, nil
}

func (r *Registry) query(ctx context.Context, what, query string, args ...any) ([]Chat, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	chats, err := scanChats(rows)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return chats, nil
}
