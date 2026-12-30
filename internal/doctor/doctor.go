// Package doctor is `crosschat doctor`: one row per health check, each
// `{ok|WARN|FAIL} {check}: {text}[ — fix: {fix}]`, or the same rows as JSON,
// as the plugin doctor contract has them.
//
//   - Run, Row: this file.
//   - log.go: the checks of the log folder.
package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/settings"
	"github.com/rezzminator/crosschat/internal/terminal"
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
	// A row is one line: an error's text may hold more than one.
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, s)
}

// Limits of the checks.
const (
	quietLimit     = 24 * time.Hour
	unclaimedLimit = 60_000 // ms
	queueTimeout   = 10 * time.Second
	overdueLimit   = 60_000 // ms
)

// unclaimedOpsLimit is how long an op may wait for its waker, in ms; tests shorten it.
var unclaimedOpsLimit int64 = 10_000

// Run checks crosschat's health against the database at dbPath and writes
// the rows to w; the log checks read what was logged since, zero meaning the
// last 24 h. It returns 0 once the checks ran, whatever they found, and 2 when
// they could not, the cause on errw.
func Run(ctx context.Context, w, errw io.Writer, asJSON bool, version, dbPath string, since time.Time) int {
	if since.IsZero() {
		since = time.Now().Add(-quietLimit)
	}
	rows, ran := checks(ctx, version, dbPath)
	code := 0
	if ran {
		rows = append(rows, logChecks(since)...)
	} else {
		code = 2
		last := rows[len(rows)-1]
		fmt.Fprintf(errw, "doctor: %s: %s\n", last.Check, last.Text)
	}
	if asJSON {
		out, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			fmt.Fprintln(errw, "doctor:", err)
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
	rows = append(rows, Row{"ok", "database", fmt.Sprintf("%s, schema %d", dbPath, schema), ""}, settingsRow())
	if err := reg.Reap(ctx); err != nil {
		return append(rows, Row{"FAIL", "reap", err.Error(), ""}), false
	}
	unnamed, scanErr := adopt.Scan(ctx, reg)
	running, err := reg.Running(ctx)
	if err != nil {
		return append(rows, Row{"FAIL", "running-chats", err.Error(), ""}), false
	}
	for _, name := range registry.Engines {
		rows = append(rows, lastEvent(ctx, reg, name, running))
	}
	rows = append(rows, deadHosts(running), unjoined(ctx, reg, running, scanErr), unnamedProcesses(unnamed, scanErr))
	for _, name := range registry.Engines {
		rows = append(rows, missing(ctx, reg, name))
	}
	rows = append(rows, plugins(ctx, reg, running)...)
	rows = append(rows, unclaimed(ctx, reg), unclaimedOps(ctx, reg), busyHeadless(running), overdueSchedules(ctx, reg), terminalBackend(), codexQueue(ctx))
	return rows, true
}

// settingsRow says what the settings file names, and what in it cannot work.
func settingsRow() Row {
	const check = "settings"
	path, err := settings.Path()
	if err != nil {
		return Row{"FAIL", check, err.Error(), ""}
	}
	cfg, err := settings.Load()
	if err != nil {
		return Row{"FAIL", check, err.Error(), "correct the file, or remove it; until then new chats start as if there were none"}
	}
	var said, wrong []string
	for _, name := range registry.Engines {
		set, ok := cfg.Engines[name]
		if !ok {
			continue
		}
		text := name
		if len(set.Homes) > 0 {
			text += " homes " + strings.Join(set.Names(), ", ")
		}
		if set.Default != "" {
			text += ", default " + set.Default
		}
		if set.Bin != "" {
			text += ", started by " + set.Bin
			if _, err := exec.LookPath(set.Bin); err != nil {
				wrong = append(wrong, fmt.Sprintf("%s bin: %v", name, err))
			}
		}
		said = append(said, text)
		eng, err := engine.For(name)
		if err != nil {
			return Row{"FAIL", check, err.Error(), ""}
		}
		if _, ok := eng.(engine.HomeVar); !ok && len(set.Homes) > 0 {
			wrong = append(wrong, name+" takes no home")
		}
		for _, h := range set.Names() {
			if _, err := os.Stat(set.Homes[h]); err != nil {
				wrong = append(wrong, fmt.Sprintf("%s home %s: %v", name, h, err))
			}
		}
	}
	switch {
	case len(wrong) > 0:
		return Row{"WARN", check, path + ": " + strings.Join(wrong, "; "), "correct the file"}
	case len(said) == 0:
		return Row{"ok", check, "no engine named in " + path, ""}
	}
	return Row{"ok", check, path + ": " + strings.Join(said, "; "), ""}
}

func lastEvent(ctx context.Context, reg *registry.Registry, name string, running []registry.Chat) Row {
	check := "last-event." + name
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
		return Row{"FAIL", "dead-hosts", fmt.Sprintf("%d running chats have no live host after reaping: %s", len(dead), strings.Join(dead, ", ")), "report this: reaping should have ended them"}
	}
	return Row{"ok", "dead-hosts", fmt.Sprintf("none among %d running chats", len(running)), ""}
}

// unnamedProcesses names the engine processes the scan saw and could not tie
// to a chat, each with why.
func unnamedProcesses(unnamed []error, scanErr error) Row {
	const check = "unnamed-processes"
	if len(unnamed) > 0 {
		out := make([]string, len(unnamed))
		for i, u := range unnamed {
			out[i] = u.Error()
		}
		return Row{"WARN", check, fmt.Sprintf("%d engine processes whose chat cannot be told: %s", len(out), strings.Join(out, "; ")), ""}
	}
	if scanErr != nil {
		return Row{"WARN", check, "not every running engine process could be read: " + scanErr.Error(), ""}
	}
	return Row{"ok", check, "none", ""}
}

// unjoined names the running chats no crosschat process serves. scanErr is
// what kept some engine processes from being read.
func unjoined(ctx context.Context, reg *registry.Registry, running []registry.Chat, scanErr error) Row {
	const check = "unjoined-chats"
	if scanErr != nil {
		return Row{"WARN", check, "not every running engine process could be read: " + scanErr.Error(), ""}
	}
	var out []string
	for _, c := range running {
		is, err := reg.Unjoined(ctx, c)
		if err != nil {
			return Row{"FAIL", check, err.Error(), ""}
		}
		// A Codex chat with no prompt yet and a pane takes one typed: it waits for nothing.
		if is && !(c.Engine == "codex" && c.Unprompted() && c.Terminal != "") {
			out = append(out, c.ChatID)
		}
	}
	if len(out) > 0 {
		return Row{"WARN", check, fmt.Sprintf("%d running chats have not loaded crosschat and take no messages yet: %s", len(out), strings.Join(out, ", ")), "run crosschat join --all"}
	}
	return Row{"ok", check, fmt.Sprintf("none among %d running chats", len(running)), ""}
}

// missing lists the engine's own running sessions the registry lacks.
func missing(ctx context.Context, reg *registry.Registry, name string) Row {
	check := "missing-sessions." + name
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

// plugins says for each engine whether it has the crosschat plugin, as the
// engine itself lists it; each takes a second or more, so all are asked at once.
func plugins(ctx context.Context, reg *registry.Registry, running []registry.Chat) []Row {
	rows := make([]Row, len(registry.Engines))
	var wg sync.WaitGroup
	for i, name := range registry.Engines {
		wg.Go(func() { rows[i] = plugin(ctx, reg, name, running) })
	}
	wg.Wait()
	return rows
}

func plugin(ctx context.Context, reg *registry.Registry, name string, running []registry.Chat) Row {
	check := "plugin." + name
	eng, err := engine.For(name)
	if err != nil {
		return Row{"FAIL", check, err.Error(), ""}
	}
	lister, ok := eng.(engine.PluginLister)
	if !ok {
		return Row{"ok", check, "not checked: " + name + " lists no plugins", ""}
	}
	if _, err := exec.LookPath(name); errors.Is(err, exec.ErrNotFound) && !slices.ContainsFunc(running, func(c registry.Chat) bool { return c.Engine == name }) {
		return Row{"ok", check, name + " is not on PATH; not needed unless you use it", ""}
	}
	homes := []string{engine.Home(name)}
	if cfg, err := settings.Load(); err == nil { // a broken file is settingsRow's to report
		for _, h := range cfg.Engines[name].Homes {
			homes = append(homes, h)
		}
	}
	for _, c := range running {
		if c.Engine == name && c.Home != "" {
			homes = append(homes, c.Home)
		}
	}
	slices.Sort(homes)
	var has, lacks, unasked, absent, unopened []string
	for _, home := range slices.Compact(homes) {
		asking, cancel := context.WithTimeout(ctx, queueTimeout)
		found, err := lister.Plugin(asking, home)
		cancel()
		if errors.Is(err, engine.ErrUnopened) {
			unopened = append(unopened, home)
		}
		if errors.Is(err, engine.ErrNoHome) {
			absent = append(absent, home+" (not set up yet)")
			continue
		}
		if err != nil {
			unasked = append(unasked, home+": "+err.Error())
			continue
		}
		if found != "" {
			has = append(has, home+": "+found)
			continue
		}
		loaded := 0 // by a flag or by hand, which no list shows
		for _, c := range running {
			if c.Engine != name || c.Home != home {
				continue
			}
			a, err := reg.Adapter(ctx, name, proc.Process{PID: c.HostPID, Start: c.HostStart})
			if err != nil {
				return Row{"FAIL", check, err.Error(), ""}
			}
			if a.PID != 0 {
				loaded++
			}
		}
		if loaded > 0 {
			has = append(has, fmt.Sprintf("%s: not in its list, loaded another way by %d running chats", home, loaded))
		} else {
			lacks = append(lacks, home)
		}
	}
	if len(has)+len(unasked)+len(lacks) == 0 && len(unopened) > 0 {
		return Row{"ok", check, "not checked: " + name + " has not been opened yet in " + strings.Join(unopened, "; "), ""}
	}
	if len(has)+len(unasked) == 0 {
		lacks = append(lacks, absent...)
	}
	if l, ok := eng.(engine.LaunchLoader); ok && l.LoadsAtLaunch() && len(has)+len(unasked) == 0 {
		return Row{"ok", check, "crosschat loads itself into each " + name + " chat it starts; one opened another way takes messages after crosschat join", ""}
	}
	if len(lacks) > 0 {
		return Row{"WARN", check, name + " does not have the crosschat plugin on, so its chats take no messages: " + strings.Join(append(lacks, unasked...), "; "), "install it there: https://github.com/rezzminator/crosschat#install"}
	}
	if len(unasked) > 0 {
		return Row{"WARN", check, "could not ask " + name + " for its plugins: " + strings.Join(unasked, "; "), ""}
	}
	return Row{"ok", check, strings.Join(has, "; "), ""}
}

func unclaimed(ctx context.Context, reg *registry.Registry) Row {
	msgs, err := reg.Unclaimed(ctx, unclaimedLimit)
	if err != nil {
		return Row{"FAIL", "unclaimed-messages", err.Error(), ""}
	}
	if len(msgs) == 0 {
		return Row{"ok", "unclaimed-messages", "none older than 60 s", ""}
	}
	parts := make([]string, len(msgs))
	for i, m := range msgs {
		reason := m.FailedReason
		if reason == "" {
			reason = "never attempted"
		}
		parts[i] = fmt.Sprintf("message %d to %s (%s)", m.ID, m.ToChat, reason)
	}
	return Row{"WARN", "unclaimed-messages", fmt.Sprintf("%d older than 60 s: %s", len(msgs), strings.Join(parts, "; ")), "a receiver that is not running gets its mail when it resumes; for a running one, see the reason"}
}

func codexQueue(ctx context.Context) Row {
	path, err := exec.LookPath("codex")
	if errors.Is(err, exec.ErrNotFound) {
		return Row{"ok", "codex-queue", "codex is not on PATH; not needed unless you use Codex", ""}
	}
	if err != nil {
		return Row{"WARN", "codex-queue", "could not look for codex: " + err.Error(), ""}
	}
	ctx, cancel := context.WithTimeout(ctx, queueTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "queue", "--help").CombinedOutput()
	if err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return Row{"WARN", "codex-queue", fmt.Sprintf("%s queue --help failed: %v: %s", path, err, first), "update Codex; crosschat wakes Codex chats with codex queue"}
	}
	return Row{"ok", "codex-queue", path + " queue is available", ""}
}

func unclaimedOps(ctx context.Context, reg *registry.Registry) Row {
	ops, err := reg.UnclaimedOps(ctx, unclaimedOpsLimit)
	if err != nil {
		return Row{"FAIL", "unclaimed-ops", err.Error(), ""}
	}
	if len(ops) == 0 {
		return Row{"ok", "unclaimed-ops", "none older than 10 s", ""}
	}
	parts := make([]string, len(ops))
	for i, o := range ops {
		parts[i] = fmt.Sprintf("%s %d for chat %s", o.Kind, o.ID, o.ChatID)
	}
	return Row{"WARN", "unclaimed-ops", fmt.Sprintf("%d older than 10 s: %s", len(ops), strings.Join(parts, "; ")), "the chat's own process takes its ops; a chat started without the crosschat plugin or hooks never does"}
}

// busyHeadless names the headless chats that are busy though no live runner
// process is running their turn.
func busyHeadless(running []registry.Chat) Row {
	var stuck []string
	for _, c := range running {
		if c.Hosting == registry.HostingHeadless && c.State == registry.StateBusy && !(c.RunnerPID != 0 && proc.Alive(c.RunnerPID, c.RunnerStart)) {
			stuck = append(stuck, c.ChatID)
		}
	}
	if len(stuck) == 0 {
		return Row{"ok", "busy-headless-chats", "every busy headless chat has a live runner", ""}
	}
	return Row{"FAIL", "busy-headless-chats", fmt.Sprintf("%d busy with no live runner: %s", len(stuck), strings.Join(stuck, ", ")), "report this: reaping should have freed them; the next call to the chat starts its turn again"}
}

func overdueSchedules(ctx context.Context, reg *registry.Registry) Row {
	all, err := reg.Schedules(ctx, false)
	if err != nil {
		return Row{"FAIL", "overdue-schedules", err.Error(), ""}
	}
	var late []string
	for _, s := range all {
		if time.Now().UnixMilli()-s.NextAt > overdueLimit {
			late = append(late, fmt.Sprintf("schedule %d", s.ID))
		}
	}
	if len(late) == 0 {
		return Row{"ok", "overdue-schedules", "none over 60 s late", ""}
	}
	return Row{"WARN", "overdue-schedules", fmt.Sprintf("%d over 60 s late: %s", len(late), strings.Join(late, ", ")), "schedules fire when a crosschat command next runs; run crosschat ls"}
}

func terminalBackend() Row {
	b, err := terminal.Pick("auto")
	switch {
	case err != nil:
		return Row{"FAIL", "terminal", err.Error(), ""}
	case b == nil:
		return Row{"WARN", "terminal", "no Herdr server runs and tmux is not on PATH: new chats start headless and capture, keys and space fail", "start Herdr or install tmux"}
	}
	return Row{"ok", "terminal", b.Name() + " is available", ""}
}
