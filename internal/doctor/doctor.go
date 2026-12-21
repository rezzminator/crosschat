// Package doctor is `crosschat doctor`: one row per health check, each
// `{ok|WARN|FAIL} {check}: {text}[ — fix: {fix}]`, or the same rows as JSON.
//
//   - Run, Row: this file.
package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Row is one check's result.
type Row struct {
	Status string `json:"status"` // ok | WARN | FAIL
	Check  string `json:"check"`
	Text   string `json:"text"`
	Fix    string `json:"fix,omitempty"`
}

func (r Row) String() string {
	s := fmt.Sprintf("%s %s: %s", r.Status, r.Check, r.Text)
	if r.Fix != "" {
		s += " — fix: " + r.Fix
	}
	return s
}

// Limits of the checks.
const (
	quietLimit     = 24 * time.Hour
	unclaimedLimit = 60_000 // ms
	queueTimeout   = 10 * time.Second
)

// Run checks crosschat's health against the database at dbPath and writes
// the rows to w. It returns 0 when every row is ok, 1 on any WARN or FAIL,
// 2 when the checks could not run.
func Run(ctx context.Context, w io.Writer, asJSON bool, version, dbPath string) int {
	rows, ran := checks(ctx, version, dbPath)
	code := 0
	for _, r := range rows {
		if r.Status != "ok" {
			code = 1
		}
	}
	if !ran {
		code = 2
	}
	if asJSON {
		out, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			fmt.Fprintln(w, "FAIL doctor: "+err.Error())
			return 2
		}
		fmt.Fprintln(w, string(out))
		return code
	}
	for _, r := range rows {
		fmt.Fprintln(w, r)
	}
	return code
}

func checks(ctx context.Context, version, dbPath string) ([]Row, bool) {
	binary, err := os.Executable()
	if err != nil {
		binary = "unknown path (" + err.Error() + ")"
	}
	rows := []Row{{"ok", "binary", fmt.Sprintf("crosschat %s at %s", version, binary), ""}}
	reg, err := registry.Open(ctx, dbPath)
	if err != nil {
		return append(rows, Row{"FAIL", "database", err.Error(), "check that the state directory is writable, or set CROSSCHAT_STATE"}), false
	}
	defer reg.Close()
	schema, err := reg.Schema(ctx)
	if err != nil {
		return append(rows, Row{"FAIL", "database", err.Error(), ""}), false
	}
	rows = append(rows, Row{"ok", "database", fmt.Sprintf("%s, schema %d", dbPath, schema), ""})
	if err := reg.Reap(ctx); err != nil {
		return append(rows, Row{"FAIL", "reap", err.Error(), ""}), false
	}
	running, err := reg.Running(ctx)
	if err != nil {
		return append(rows, Row{"FAIL", "running chats", err.Error(), ""}), false
	}
	for _, name := range registry.Engines {
		rows = append(rows, lastEvent(ctx, reg, name, running))
	}
	rows = append(rows, deadHosts(running))
	for _, name := range registry.Engines {
		rows = append(rows, missing(ctx, reg, name))
	}
	rows = append(rows, unclaimed(ctx, reg), codexQueue(ctx))
	return rows, true
}

func lastEvent(ctx context.Context, reg *registry.Registry, name string, running []registry.Chat) Row {
	check := "last event " + name
	n := 0
	for _, c := range running {
		if c.Engine == name {
			n++
		}
	}
	ms, err := reg.LastEvent(ctx, name)
	if err != nil {
		return Row{"FAIL", check, err.Error(), ""}
	}
	if ms == 0 {
		return Row{"ok", check, fmt.Sprintf("never seen (%d running chats)", n), ""}
	}
	at := time.UnixMilli(ms)
	text := fmt.Sprintf("%s (%d running chats)", at.Format("2006-01-02 15:04:05"), n)
	if n > 0 && time.Since(at) > quietLimit {
		return Row{"WARN", check, text + "; nothing captured in 24 h", "check that the crosschat plugin's hooks are enabled in " + name}
	}
	return Row{"ok", check, text, ""}
}

// deadHosts lists running rows whose host is gone; Reap ran just before, so
// any is a fault.
func deadHosts(running []registry.Chat) Row {
	var dead []string
	for _, c := range running {
		if c.HostPID > 0 && !proc.Alive(c.HostPID, c.HostStart) {
			dead = append(dead, fmt.Sprintf("%s (pid %d)", c.ChatID, c.HostPID))
		}
	}
	if len(dead) > 0 {
		return Row{"FAIL", "dead hosts", fmt.Sprintf("%d running chats have no live host after reaping: %s", len(dead), strings.Join(dead, ", ")), "report this: reaping should have ended them"}
	}
	return Row{"ok", "dead hosts", fmt.Sprintf("none among %d running chats", len(running)), ""}
}

// missing lists the engine's own running sessions the registry lacks.
func missing(ctx context.Context, reg *registry.Registry, name string) Row {
	check := "missing " + name + " sessions"
	eng, err := engine.For(name)
	if err != nil {
		return Row{"FAIL", check, err.Error(), ""}
	}
	lister, ok := eng.(engine.SessionLister)
	if !ok {
		return Row{"ok", check, "not checked: " + name + " keeps no list of running sessions crosschat can read", ""}
	}
	sessions, err := lister.RunningSessions(engine.Home(name))
	if err != nil {
		return Row{"FAIL", check, "could not list running sessions: " + err.Error(), ""}
	}
	var absent []string
	for _, sid := range sessions {
		c, found, err := reg.BySession(ctx, name, sid)
		if err != nil {
			return Row{"FAIL", check, err.Error(), ""}
		}
		if !found || !c.Running() {
			absent = append(absent, sid)
		}
	}
	if len(absent) > 0 {
		return Row{"WARN", check, fmt.Sprintf("%d of %d running sessions are not recorded: %s", len(absent), len(sessions), strings.Join(absent, ", ")), "enable the crosschat plugin in those sessions; each is recorded at its next event"}
	}
	return Row{"ok", check, fmt.Sprintf("all %d running sessions recorded", len(sessions)), ""}
}

func unclaimed(ctx context.Context, reg *registry.Registry) Row {
	msgs, err := reg.Unclaimed(ctx, unclaimedLimit)
	if err != nil {
		return Row{"FAIL", "unclaimed messages", err.Error(), ""}
	}
	if len(msgs) == 0 {
		return Row{"ok", "unclaimed messages", "none older than 60 s", ""}
	}
	parts := make([]string, len(msgs))
	for i, m := range msgs {
		reason := m.FailedReason
		if reason == "" {
			reason = "never attempted"
		}
		parts[i] = fmt.Sprintf("message %d to %s (%s)", m.ID, m.ToChat, reason)
	}
	return Row{"WARN", "unclaimed messages", fmt.Sprintf("%d older than 60 s: %s", len(msgs), strings.Join(parts, "; ")), "a receiver that is not running gets its mail when it resumes; for a running one, see the reason"}
}

func codexQueue(ctx context.Context) Row {
	path, err := exec.LookPath("codex")
	if errors.Is(err, exec.ErrNotFound) {
		return Row{"ok", "codex queue", "codex is not on PATH; not needed unless you use Codex", ""}
	}
	if err != nil {
		return Row{"WARN", "codex queue", "could not look for codex: " + err.Error(), ""}
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "queue", "--help").CombinedOutput()
	if err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return Row{"WARN", "codex queue", fmt.Sprintf("%s queue --help failed: %v: %s", path, err, first), "update Codex; crosschat wakes Codex chats with codex queue"}
	}
	return Row{"ok", "codex queue", path + " queue is available", ""}
}
