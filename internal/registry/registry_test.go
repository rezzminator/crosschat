package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func openTemp(t *testing.T) *Registry {
	t.Helper()
	r, err := Open(context.Background(), filepath.Join(t.TempDir(), "state", "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// chain lists a chat's sessions in the order they were recorded.
func chain(t *testing.T, r *Registry, chatID string) []string {
	t.Helper()
	rows, err := r.db.Query("SELECT session_id || '<' || previous_session_id || '|' || source FROM session WHERE chat_id = ? ORDER BY started_at, rowid", chatID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestOpenCreatesAPrivateDatabaseAndRefusesANewerSchema(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "crosschat.db")
	r, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := r.Schema(ctx); err != nil || n != 6 {
		t.Fatalf("Schema() = %d, %v; want 6", n, err)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("mode of %s = %v, %v; want %v", p, info.Mode().Perm(), err, want)
		}
	}
	// A database an older binary made has no reload table: an open adds it, the schema number as it was.
	if _, err := r.db.Exec("DROP TABLE reload"); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if r, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	_, waits, err := r.PendingReload(ctx, "none")
	if n, schemaErr := r.Schema(ctx); err != nil || waits || schemaErr != nil || n != 6 {
		t.Fatalf("an older database reopened: pending = %v, %v, schema %d, %v; want false, schema 6", waits, err, n, schemaErr)
	}
	if _, err := r.db.Exec("UPDATE meta SET value = '7' WHERE key = 'schema'"); err != nil {
		t.Fatal(err)
	}
	r.Close()
	_, err = Open(ctx, path)
	want := "open database " + path + ": database schema 7 is newer than this binary's schema 6; update crosschat"
	if err == nil || err.Error() != want {
		t.Fatalf("Open(newer) error = %v; want %q", err, want)
	}
}

func TestOpenRacingFirstOpensAllSucceed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state", "crosschat.db")
	const n = 12
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		go func() {
			<-start
			r, err := Open(ctx, path)
			if err == nil {
				err = r.Close()
			}
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("Open of %s racing %d other first opens: %v; want nil", path, n-1, err)
		}
	}
}

func TestRecordFollowsAChatThroughItsLife(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	host := Event{Engine: "claude", HostPID: 4242, HostStart: "100.000001", Home: "/h/.claude", Wake: "/tmp/sock-a"}
	at := func(s int) time.Time { return time.UnixMilli(int64(1_000_000 + s)) }
	with := func(e Event, mutate func(*Event)) Event { mutate(&e); return e }

	type view struct {
		Session, State, Name, NameSource, Directory, Model, Effort, Origin, LastPrompt, LastAnswer, EndReason, Wake string
		Prompts                                                                                                     int
		EndedAt                                                                                                     int64
	}
	see := func(c Chat) view {
		return view{c.SessionID, c.State, c.Name, c.NameSource, c.Directory, c.Model, c.Effort, c.Origin, c.LastPrompt, c.LastAnswer, c.EndReason, c.Wake, c.PromptCount, c.EndedAt}
	}
	var first string
	for _, step := range []struct {
		name  string
		event Event
		same  bool // the chat id stays the first chat's
		want  view
	}{
		{"start mints a started chat", with(host, func(e *Event) {
			e.Kind, e.SessionID, e.Source, e.Directory, e.Model, e.At = Start, "s1", "startup", "/work/demo", "m1", at(1)
		}), false, view{Session: "s1", State: "idle", Directory: "/work/demo", Model: "m1", Origin: "started", Wake: "/tmp/sock-a"}},
		{"prompt makes it busy", with(host, func(e *Event) { e.Kind, e.SessionID, e.Prompt, e.At = Prompt, "s1", "hello", at(2) }),
			true, view{Session: "s1", State: "busy", Directory: "/work/demo", Model: "m1", Origin: "started", LastPrompt: "hello", Prompts: 1, Wake: "/tmp/sock-a"}},
		{"stop stores the answer", with(host, func(e *Event) { e.Kind, e.SessionID, e.Answer, e.Effort, e.At = Stop, "s1", "pong", "high", at(3) }),
			true, view{Session: "s1", State: "idle", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a"}},
		{"clear keeps the chat and moves its session", with(host, func(e *Event) { e.Kind, e.SessionID, e.Source, e.At = Start, "s2", "clear", at(4) }),
			true, view{Session: "s2", State: "idle", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a"}},
		{"an auto name is taken", with(host, func(e *Event) {
			e.Kind, e.SessionID, e.Name, e.NameSource, e.At = Refresh, "s2", "au:to\nname", "auto", at(5)
		}),
			true, view{Session: "s2", State: "idle", Name: "autoname", NameSource: "auto", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a"}},
		{"a user name outranks it", with(host, func(e *Event) {
			e.Kind, e.SessionID, e.Name, e.NameSource, e.State, e.At = Refresh, "s2", "mine", "user", "busy", at(6)
		}),
			true, view{Session: "s2", State: "busy", Name: "mine", NameSource: "user", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a"}},
		{"an engine name does not replace a user name", with(host, func(e *Event) {
			e.Kind, e.SessionID, e.Name, e.NameSource, e.At = Refresh, "s2", "theirs", "engine", at(7)
		}),
			true, view{Session: "s2", State: "busy", Name: "mine", NameSource: "user", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a"}},
		{"end closes it", with(host, func(e *Event) { e.Kind, e.SessionID, e.Source, e.At = End, "s2", "prompt_input_exit", at(8) }),
			true, view{Session: "s2", State: "ended", Name: "mine", NameSource: "user", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a", EndReason: "prompt_input_exit", EndedAt: 1_000_008}},
		{"a refresh never revives it", with(host, func(e *Event) { e.Kind, e.SessionID, e.State, e.At = Refresh, "s2", "idle", at(9) }),
			true, view{Session: "s2", State: "ended", Name: "mine", NameSource: "user", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-a", EndReason: "prompt_input_exit", EndedAt: 1_000_008}},
		{"resuming the first session revives the chat on it", with(host, func(e *Event) {
			e.Kind, e.SessionID, e.Source, e.Wake, e.At = Start, "s1", "resume", "/tmp/sock-b", at(10)
		}),
			true, view{Session: "s1", State: "idle", Name: "mine", NameSource: "user", Directory: "/work/demo", Model: "m1", Effort: "high", Origin: "started", LastPrompt: "hello", LastAnswer: "pong", Prompts: 1, Wake: "/tmp/sock-b"}},
	} {
		got, err := r.Record(ctx, step.event)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if first == "" {
			first = got.ChatID
		}
		if step.same != (got.ChatID == first) && step.same {
			t.Fatalf("%s: chat id %s; want the first chat %s", step.name, got.ChatID, first)
		}
		if see(got) != step.want {
			t.Fatalf("%s:\n got %+v\nwant %+v", step.name, see(got), step.want)
		}
		stored, err := r.Get(ctx, got.ChatID)
		if err != nil || stored != got {
			t.Fatalf("%s: stored %+v, %v; want the returned row %+v", step.name, stored, err, got)
		}
	}
	if got, want := chain(t, r, first), []string{"s1<|startup", "s2<s1|clear"}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("session chain = %q; want %q", got, want)
	}
	if ms, err := r.LastEvent(ctx, "claude"); err != nil || ms != 1_000_010 {
		t.Fatalf("LastEvent(claude) = %d, %v; want 1000010 (the last non-refresh event)", ms, err)
	}
	if ms, err := r.LastEvent(ctx, "codex"); err != nil || ms != 0 {
		t.Fatalf("LastEvent(codex) = %d, %v; want 0", ms, err)
	}
}

func TestRecordEndsTheChatANewSessionReplaced(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		engine   string
		kind     Kind
		source   string
		oldState string
		oldEnd   string
		newOrig  string
	}{
		{"claude", Start, "startup", "ended", "replaced", "started"},
		{"codex", Start, "startup", "ended", "replaced", "started"},
		{"codex", Refresh, "", "ended", "replaced", "adopted"},
		{"claude", Start, "compact", "ended", "replaced", "started"}, // two running chats on the host: the compaction cannot pick one
		{"opencode", Start, "startup", "idle", "", "started"},
	} {
		t.Run(row.engine+" "+row.kind.String()+" "+row.source, func(t *testing.T) {
			r := openTemp(t)
			host := Event{Engine: row.engine, HostPID: 77, HostStart: "s"}
			old := host
			old.Kind, old.SessionID, old.Source = Start, "old", "startup"
			oldChat, err := r.Record(ctx, old)
			if err != nil {
				t.Fatal(err)
			}
			other := Event{Engine: row.engine, HostPID: 77, HostStart: "another start", Kind: Start, SessionID: "other", Source: "startup"}
			if _, err := r.Record(ctx, other); err != nil {
				t.Fatal(err)
			}
			if row.source == "compact" {
				// A second running chat on the same host, adopted at a prompt, makes the compaction ambiguous.
				if _, err := r.Record(ctx, Event{Engine: row.engine, Kind: Prompt, SessionID: "twin"}); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Record(ctx, Event{Engine: row.engine, Kind: Refresh, SessionID: "twin", HostPID: 77, HostStart: "s"}); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Record(ctx, Event{Engine: row.engine, Kind: Prompt, SessionID: "old"}); err != nil {
					t.Fatal(err)
				}
			}
			next := host
			next.Kind, next.SessionID, next.Source = row.kind, "new", row.source
			newChat, err := r.Record(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			if newChat.ChatID == oldChat.ChatID || newChat.Origin != row.newOrig {
				t.Fatalf("new chat = %s origin %q; want a new chat, origin %q", newChat.ChatID, newChat.Origin, row.newOrig)
			}
			oldNow, err := r.Get(ctx, oldChat.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			wantOld := row.oldState
			if oldNow.State != wantOld || oldNow.EndReason != row.oldEnd {
				t.Fatalf("old chat = %s %q; want %s %q", oldNow.State, oldNow.EndReason, wantOld, row.oldEnd)
			}
			if row.oldEnd == "replaced" {
				otherChat, _, err := r.BySession(ctx, row.engine, "other")
				if err != nil || otherChat.State != "idle" {
					t.Fatalf("a chat of another process (another start) = %s, %v; want idle", otherChat.State, err)
				}
			}
		})
	}
}

// The Stop hook of a killed chat's dying process does not bring the chat back.
func TestRecordKeepsAKilledChatKilledThroughALateStop(t *testing.T) {
	r := openTemp(t)
	var c Chat
	for _, e := range []Event{{Kind: Start}, {Kind: End, Source: "killed"}, {Kind: Stop, Answer: "late"}} {
		e.Engine, e.SessionID = "claude", "s"
		var err error
		if c, err = r.Record(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	if c.State != StateEnded || c.EndReason != "killed" {
		t.Errorf("after a late Stop = %s %q; want ended killed", c.State, c.EndReason)
	}
}

// A replaced chat's own process ends after its place was given away: that end keeps the reason, a
// deliberate one still takes it.
func TestRecordKeepsAReplacedChatsReasonThroughItsProcessEnd(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct{ source, want string }{{"other", "replaced"}, {"", "replaced"}, {"killed", "killed"}} {
		r := openTemp(t)
		var c Chat
		for _, e := range []Event{{Kind: Start}, {Kind: End, Source: "replaced"}, {Kind: End, Source: row.source}} {
			e.Engine, e.SessionID = "claude", "s"
			var err error
			if c, err = r.Record(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		if c.State != StateEnded || c.EndReason != row.want {
			t.Errorf("after an End %q = %s %q; want ended %q", row.source, c.State, c.EndReason, row.want)
		}
	}
}

func TestRecordRefusesMalformedEventsAndCutsLongText(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	for _, row := range []struct {
		event Event
		want  string
	}{
		{Event{Engine: "claude", SessionID: "x"}, "record: unknown event kind 0"},
		{Event{Kind: Start, Engine: "vim", SessionID: "x"}, `record: unknown engine "vim"`},
		{Event{Kind: Start, Engine: "claude"}, "record: event has no session id"},
		{Event{Kind: Start, Engine: "claude", SessionID: "x", NameSource: "derived"}, `record: unknown name source "derived"`},
		{Event{Kind: Refresh, Engine: "claude", SessionID: "x", State: "ended"}, `record: a refresh cannot set state "ended"`},
	} {
		if _, err := r.Record(ctx, row.event); err == nil || err.Error() != row.want {
			t.Errorf("Record(%+v) error = %v; want %q", row.event, err, row.want)
		}
	}
	long := strings.Repeat("é", MaxText) // 2 bytes each
	c, err := r.Record(ctx, Event{Kind: Prompt, Engine: "claude", SessionID: "x", Prompt: long})
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("é", MaxText/2) + cutMarker; c.LastPrompt != want {
		t.Fatalf("cut prompt has %d bytes ending %q; want %d bytes", len(c.LastPrompt), c.LastPrompt[len(c.LastPrompt)-40:], len(want))
	}
	exact := strings.Repeat("a", MaxText)
	if c, err = r.Record(ctx, Event{Kind: Stop, Engine: "claude", SessionID: "x", Answer: exact}); err != nil || c.LastAnswer != exact {
		t.Fatalf("answer of exactly MaxText bytes stored as %d bytes, %v; want it whole", len(c.LastAnswer), err)
	}
	if c.Origin != "adopted" || c.DisplayName() != "chat-"+c.ChatID[len(c.ChatID)-4:] {
		t.Fatalf("chat first seen at a prompt: origin %q, display %q; want adopted, chat-%s", c.Origin, c.DisplayName(), c.ChatID[len(c.ChatID)-4:])
	}
}

func TestReapClosesChatsWhoseHostIsGone(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	start, err := proc.Start(child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	self, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []Event{
		{Kind: Start, Engine: "claude", SessionID: "gone", HostPID: child.Process.Pid, HostStart: start},
		{Kind: Start, Engine: "codex", SessionID: "here", HostPID: os.Getpid(), HostStart: self},
		{Kind: Start, Engine: "opencode", SessionID: "reused", HostPID: os.Getpid(), HostStart: self + "0"},
		{Kind: Start, Engine: "opencode", SessionID: "unknown host"},
	} {
		if _, err := r.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	child.Process.Kill()
	child.Wait()
	if err := r.Reap(ctx); err != nil {
		t.Fatal(err)
	}
	for session, want := range map[string]string{"gone": "ended lost", "here": "idle ", "reused": "ended lost", "unknown host": "idle "} {
		engine := map[string]string{"gone": "claude", "here": "codex", "reused": "opencode", "unknown host": "opencode"}[session]
		c, _, err := r.BySession(ctx, engine, session)
		if err != nil || c.State+" "+c.EndReason != want {
			t.Errorf("chat of %s after Reap = %q, %v; want %q", session, c.State+" "+c.EndReason, err, want)
		}
	}
}

// asked is a terminal backend that answers Alive alone.
type asked struct {
	terminal.Backend
	alive bool
	err   error
}

func (a asked) Alive(context.Context, terminal.Ref) (bool, error) { return a.alive, a.err }

// A chat whose engine ended before it reported a session has no process to say so: its terminal does.
func TestReapEndsAChatWhoseTerminalWentBeforeAnyProcessReported(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	self, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	real, asks, hung := TerminalFor, 0, 0
	t.Cleanup(func() { TerminalFor = real })
	TerminalFor = func(ref terminal.Ref, owner proc.Process) (terminal.Backend, error) {
		asks++
		switch ref {
		case "fake:standing":
			return asked{alive: true}, nil
		case "fake:gone":
			return asked{}, nil
		case "fake:silent":
			return asked{err: errors.New("no answer")}, nil
		case "hung:a:1", "hung:a:2":
			hung++
			return asked{err: errors.New("no answer")}, nil
		}
		return real(ref, owner)
	}
	// Short: a unix socket path has little room, and macOS's temp folder is long.
	dir, err := os.MkdirTemp("", "rp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	rows := []struct {
		name, hosting, terminal string
		hosted, reported        bool
		want                    string
	}{
		{name: "tmux socket missing", terminal: "tmux:" + filepath.Join(dir, "cc-1") + ":%0", want: "ended lost"},
		{name: "Herdr server gone", terminal: "herdr:" + filepath.Join(dir, "herdr.sock") + ":term_1", want: "ended lost"},
		{name: "pane gone", terminal: "fake:gone", want: "ended lost"},
		{name: "pane gone, session known, host replaced", terminal: "fake:gone", reported: true, want: "ended lost"},
		{name: "starting, or held at a login or trust screen", terminal: "fake:standing", want: "idle "},
		{name: "terminal that cannot be asked", terminal: "fake:silent", want: "idle "},
		{name: "server that does not answer", terminal: "hung:a:1", want: "idle "},
		{name: "its second chat, not asked again", terminal: "hung:a:2", want: "idle "},
		{name: "terminal nothing drives", terminal: "odd:1", want: "idle "},
		{name: "terminal not recorded yet", want: "idle "},
		{name: "live process, terminal gone", terminal: "fake:gone", hosted: true, want: "idle "},
		{name: "headless", hosting: HostingHeadless, terminal: "fake:gone", want: "idle "},
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		c, err := r.Mint(ctx, Chat{Engine: "claude", Hosting: row.hosting, Terminal: row.terminal})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = c.ChatID
		if row.reported {
			if _, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s1", ChatID: c.ChatID}); err != nil {
				t.Fatal(err)
			}
		}
		if row.hosted {
			if _, err := r.Set(ctx, c.ChatID, Patch{Host: &proc.Process{PID: os.Getpid(), Start: self}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The wakers' reap, each second in every chat, asks no terminal.
	if err := r.ReapHosts(ctx); err != nil || asks != 0 {
		t.Fatalf("ReapHosts = %v after %d looks at a terminal; want none", err, asks)
	}
	if err := r.Reap(ctx); err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		c, err := r.Get(ctx, ids[i])
		if err != nil || c.State+" "+c.EndReason != row.want || (c.EndedAt != 0) != (row.want == "ended lost") {
			t.Errorf("%s: after Reap %q ended at %d, %v; want %q", row.name, c.State+" "+c.EndReason, c.EndedAt, err, row.want)
		}
	}
	if hung != 1 {
		t.Errorf("a server that does not answer was asked %d times in one Reap; want 1", hung)
	}
	// An engine that reports after all runs on as that chat.
	if c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "late", ChatID: ids[2]}); err != nil || c.ChatID != ids[2] || c.State != StateIdle {
		t.Errorf("a late first session = chat %s %s, %v; want %s idle", c.ChatID, c.State, err, ids[2])
	}
}

func TestMailboxClaimsEachMessageOnce(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	to, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "to"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Send(ctx, to, nil, "a shell", strings.Repeat("x", MaxBody+1), false); err == nil || err.Error() != "message is 262145 bytes; the limit is 262144" {
		t.Fatalf("Send(too long) error = %v", err)
	}
	if _, err := r.Send(ctx, to, nil, "a shell", strings.Repeat("x", MaxBody), false); err != nil {
		t.Fatalf("Send(exactly MaxBody) = %v; want it stored", err)
	}
	second, err := r.Send(ctx, to, nil, "a shell", "two", true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Claim(ctx, to.ChatID, ByWake)
	if err != nil || len(got) != 2 || got[0].ID != second-1 || got[1].ID != second || got[1].Body != "two" || !got[1].AwaitsAnswer || got[1].ClaimedBy != "wake" || got[1].Attempts != 1 {
		t.Fatalf("Claim = %+v, %v; want both messages oldest first, claimed by wake", got, err)
	}
	if again, err := r.Claim(ctx, to.ChatID, ByHook); err != nil || len(again) != 0 {
		t.Fatalf("second Claim = %+v, %v; want nothing", again, err)
	}
	if err := r.Delivered(ctx, got[0].ID); err != nil {
		t.Fatal(err)
	}
	// The wake path gives up on a message after WakeAttempts releases; the hook drain still takes it.
	held := got[1].ClaimedAt
	for attempt := 1; attempt < WakeAttempts; attempt++ {
		if err := r.Release(ctx, second, held, fmt.Sprintf("refused %d", attempt)); err != nil {
			t.Fatal(err)
		}
		if again, err := r.Claim(ctx, to.ChatID, ByWake); err != nil || len(again) != 1 || again[0].Attempts != attempt+1 {
			t.Fatalf("wake claim %d = %+v, %v; want the message at attempt %d", attempt+1, again, err, attempt+1)
		} else {
			held = again[0].ClaimedAt
		}
	}
	if err := r.Release(ctx, second, held, "refused 5"); err != nil {
		t.Fatal(err)
	}
	if again, err := r.Claim(ctx, to.ChatID, ByWake); err != nil || len(again) != 0 {
		t.Fatalf("wake claim after %d attempts = %+v, %v; want nothing", WakeAttempts, again, err)
	}
	m, err := r.Message(ctx, second)
	if err != nil || m.FailedReason != "refused 5" || m.ClaimedAt != 0 {
		t.Fatalf("released message = %+v, %v; want reason \"refused 5\", unclaimed", m, err)
	}
	if hook, err := r.Claim(ctx, to.ChatID, ByHook); err != nil || len(hook) != 1 || hook[0].ID != second {
		t.Fatalf("hook claim = %+v, %v; want message %d", hook, err, second)
	}
	if _, err := r.Claim(ctx, to.ChatID, "pane"); err == nil || err.Error() != `claim: unknown claimer "pane"` {
		t.Fatalf("Claim(by pane) error = %v", err)
	}
}

func TestReapReleasesAnExpiredClaimAndUnclaimedListsOldMail(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	base := time.UnixMilli(5_000_000)
	now := base
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = time.Now })
	to, err := r.Record(ctx, Event{Kind: Start, Engine: "codex", SessionID: "to"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.Send(ctx, to, nil, "a shell", "hi", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Claim(ctx, to.ChatID, ByWake); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		after     time.Duration
		claimed   bool
		unclaimed int
	}{
		{ClaimLease * time.Millisecond, true, 0},
		{ClaimLease*time.Millisecond + time.Millisecond, false, 0},
		{2*ClaimLease*time.Millisecond + time.Millisecond, false, 1},
	} {
		now = base.Add(step.after)
		if err := r.Reap(ctx); err != nil {
			t.Fatal(err)
		}
		m, err := r.Message(ctx, id)
		if err != nil || (m.ClaimedAt != 0) != step.claimed {
			t.Fatalf("after %v: message %+v, %v; want claimed=%v", step.after, m, err, step.claimed)
		}
		old, err := r.Unclaimed(ctx, 2*ClaimLease)
		if err != nil || len(old) != step.unclaimed {
			t.Fatalf("after %v: Unclaimed = %+v, %v; want %d", step.after, old, err, step.unclaimed)
		}
		if !step.claimed && m.FailedReason != "claim expired undelivered" {
			t.Fatalf("after %v: reason %q; want claim expired undelivered", step.after, m.FailedReason)
		}
	}
}

// TestLookupsUseTheirIndexAt10000Chats holds requirement 9: the name, session,
// chat, host and pending-mail lookups are index searches, never scans.
func TestLookupsUseTheirIndexAt10000Chats(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	tx, err := r.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10_000 {
		id := fmt.Sprintf("0190%04x-0000-7000-8000-%012x", i%65536, i)
		state := "ended"
		if i%50 == 0 {
			state = "idle"
		}
		if _, err := tx.Exec("INSERT INTO chat(chat_id, engine, session_id, name, origin, host_pid, state, born_at, updated_at) VALUES (?, ?, ?, ?, 'started', ?, ?, ?, ?)", id, Engines[i%3], fmt.Sprintf("session-%d", i), fmt.Sprintf("chat-%d", i), 1000+i, state, i, i); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO session(engine, session_id, chat_id, started_at) VALUES (?, ?, ?, ?)", Engines[i%3], fmt.Sprintf("session-%d", i), id, i); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO message(to_chat, body, created_at, delivered_at) VALUES (?, 'b', ?, ?)", id, i, i%2); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bySession, sessions := among([]string{"session-77", "session-78"})
	for _, row := range []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{"name", queryName, []any{"chat-77"}, "SEARCH chat USING INDEX chat_name (name=?)"},
		{"session", querySessionChat, []any{"claude", "session-77"}, "SEARCH session USING INDEX sqlite_autoindex_session_1 (engine=? AND session_id=?)"},
		{"session of any engine", queryAnySessionChat, []any{"session-77"}, "SEARCH session USING INDEX sqlite_autoindex_session_1 (engine=? AND session_id=?)"},
		{"chat", queryChat, []any{"x"}, "SEARCH chat USING INDEX sqlite_autoindex_chat_1 (chat_id=?)"},
		{"chat id prefix", queryIDPrefix, []any{"0190004d", "0190004d~"}, "SEARCH chat USING INDEX sqlite_autoindex_chat_1 (chat_id>? AND chat_id<?)"},
		{"running", queryRunning, nil, "SEARCH chat USING INDEX chat_running (host_pid>?)"},
		{"host", queryOnHost, []any{1077, "claude", ""}, "SEARCH chat USING INDEX chat_running (host_pid=?)"},
		{"pending mail", queryWaiting, []any{"x"}, "SEARCH message USING INDEX message_pending (to_chat=?)"},
		{"killed count", queryKilledCount, nil, "SEARCH chat USING COVERING INDEX chat_killed (killed_at>?)"},
		{"ended by session", hiddenQuery(bySession), append([]any{false}, sessions...), "SEARCH chat USING INDEX chat_session (engine=? AND session_id=?)"},
		{"namesakes", queryNamesakes, []any{"chat-77"}, "SEARCH chat USING INDEX chat_name (name=?)"},
		{"waking mail", "SELECT " + chatColumns + " FROM chat WHERE " + wakeDue, nil, "SEARCH chat USING INDEX sqlite_autoindex_chat_1 (chat_id=?)"},
	} {
		plan := explain(t, r.db, row.query, row.args...)
		if plan[0] != row.want {
			t.Errorf("%s plan = %q; want first step %q", row.name, plan, row.want)
		}
	}
	start := time.Now()
	chats, err := r.ByName(ctx, "CHAT-9950")
	if err != nil || len(chats) != 1 || chats[0].SessionID != "session-9950" {
		t.Fatalf("ByName(CHAT-9950) = %+v, %v; want session-9950", chats, err)
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("a name lookup on 10,000 chats took %v; want under 50 ms", took)
	}
}

func explain(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if len(out) == 0 {
		t.Fatalf("explain %q: no plan", query)
	}
	return out
}

func TestClaimHoldsAnAfterRowUntilItsTurnSettled(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	if _, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", At: time.UnixMilli(1000)}); err != nil {
		t.Fatal(err)
	}
	c, _, err := r.BySession(ctx, "claude", "s")
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.Post(ctx, Mail{To: c, Body: "first", Interrupt: true})
	if err != nil {
		t.Fatal(err)
	}
	then, err := r.Post(ctx, Mail{To: c, Body: "then", AfterID: first})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Post(ctx, Mail{To: c, Body: "last", AfterID: then}); err != nil {
		t.Fatal(err)
	}
	defer func(f func() time.Time) { clock = f }(clock)
	now := int64(2000)
	clock = func() time.Time { return time.UnixMilli(now) }
	claim := func() string {
		// each delivery lands after every event recorded before it
		now += 10
		t.Helper()
		ms, err := r.Claim(ctx, c.ChatID, ByWake)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range ms {
			out = append(out, fmt.Sprintf("%s interrupt=%v after=%d", m.Body, m.Interrupt, m.AfterID))
			if err := r.Delivered(ctx, m.ID); err != nil {
				t.Fatal(err)
			}
		}
		return strings.Join(out, ",")
	}
	for _, step := range []struct {
		name  string
		event *Event
		want  string
	}{
		{"the first only", nil, "first interrupt=true after=0"},
		{"delivered, not answered", &Event{Kind: Prompt}, ""},
		{"answered, idle", &Event{Kind: Stop, At: time.UnixMilli(2011)}, "then interrupt=false after=1"},
		{"then delivered, turn running", &Event{Kind: Prompt, At: time.UnixMilli(2031)}, ""},
		{"turn ended in an error, no answer", &Event{Kind: Refresh, Error: "overloaded", At: time.UnixMilli(2032)}, "last interrupt=false after=2"},
	} {
		if step.event != nil {
			e := *step.event
			e.Engine, e.SessionID = "claude", "s"
			if _, err := r.Record(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		if got := claim(); got != step.want {
			t.Fatalf("%s: claimed %q; want %q", step.name, got, step.want)
		}
	}
}

func TestClaimTakesACommandAloneIntoAnIdleChat(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name    string
		mail    []string // a leading "!" asks to interrupt
		state   string
		hosting string
		by      string
		tired   bool // the first message has no wake attempt left
		want    string
	}{
		{"messages up to the command", []string{"a", "b", "/compact", "c"}, StateIdle, HostingPane, ByWake, false, "a,b"},
		{"the command alone", []string{"/compact", "/clear", "c"}, StateIdle, HostingPane, ByWake, false, "/compact"},
		{"with arguments", []string{"/review:deep main now"}, StateIdle, HostingPane, ByWake, false, "/review:deep main now"},
		{"a busy chat keeps it waiting", []string{"/compact", "c"}, StateBusy, HostingPane, ByWake, false, ""},
		{"a busy chat it interrupts", []string{"!/compact", "c"}, StateBusy, HostingPane, ByWake, false, "/compact"},
		{"a waiting chat keeps it waiting", []string{"/compact"}, StateWaiting, HostingPane, ByWake, false, ""},
		{"a headless chat starts a turn with it", []string{"/compact", "c"}, StateBusy, HostingHeadless, ByWake, false, "/compact"},
		{"a hook leaves it", []string{"/compact", "c"}, StateIdle, HostingPane, ByHook, false, ""},
		{"a hook stops at it", []string{"a", "/compact", "c"}, StateIdle, HostingPane, ByHook, false, "a"},
		{"one given up holds nothing back", []string{"/compact", "c"}, StateIdle, HostingPane, ByWake, true, "c"},
		{"nor for the hook", []string{"/compact", "c"}, StateIdle, HostingPane, ByHook, true, "c"},
		{"paths and slashes are messages", []string{"/etc/hosts is wrong", "/ alone", "//x", "/9", "say /compact"}, StateBusy, HostingPane, ByWake, false, "/etc/hosts is wrong,/ alone,//x,/9,say /compact"},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			c, err := r.Mint(ctx, Chat{Engine: "claude", Hosting: row.hosting})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", ChatID: c.ChatID}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Record(ctx, Event{Kind: Refresh, Engine: "claude", SessionID: "s", State: row.state}); err != nil {
				t.Fatal(err)
			}
			for i, body := range row.mail {
				id, err := r.Post(ctx, Mail{To: c, Body: strings.TrimPrefix(body, "!"), Interrupt: strings.HasPrefix(body, "!")})
				if err != nil {
					t.Fatal(err)
				}
				for n := 0; i == 0 && row.tired && n < WakeAttempts; n++ {
					if got, err := r.Claim(ctx, c.ChatID, ByWake); err != nil || len(got) != 1 {
						t.Fatalf("claim %d = %+v, %v", n+1, got, err)
					}
					// a claim put back does not count
					m, err := r.Message(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					if err := r.Defer(ctx, id, m.ClaimedAt, "not yet"); err != nil {
						t.Fatal(err)
					}
					got, err := r.Claim(ctx, c.ChatID, ByWake)
					if err != nil || len(got) != 1 || got[0].Attempts != n+1 || got[0].FailedReason != "not yet" {
						t.Fatalf("claim after Defer = %+v, %v; want attempt %d", got, err, n+1)
					}
					if err := r.Release(ctx, id, got[0].ClaimedAt, "no"); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, err := r.Claim(ctx, c.ChatID, row.by)
			var bodies []string
			for _, m := range got {
				bodies = append(bodies, m.Body)
			}
			if err != nil || strings.Join(bodies, ",") != row.want {
				t.Fatalf("Claim = %q, %v; want %q", bodies, err, row.want)
			}
		})
	}
}

// A command need not start a turn: what follows it goes once the chat stayed
// idle for commandSettle after its delivery.
func TestClaimFollowsACommandThatStartsNoTurn(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		body string
		ago  int64
		want int
	}{{"/compact", commandSettle + 1000, 1}, {"/compact", commandSettle - 2000, 0}, {"compact", commandSettle + 1000, 0}} {
		r := openTemp(t)
		c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s"})
		if err != nil {
			t.Fatal(err)
		}
		first, err := r.Post(ctx, Mail{To: c, Body: row.body})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Post(ctx, Mail{To: c, Body: "then", AfterID: first}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.db.ExecContext(ctx, "UPDATE message SET delivered_at = ? WHERE message_id = ?", time.Now().UnixMilli()-row.ago, first); err != nil {
			t.Fatal(err)
		}
		if got, err := r.Claim(ctx, c.ChatID, ByWake); err != nil || len(got) != row.want {
			t.Errorf("%q delivered %d ms ago: claimed %+v, %v; want %d message(s)", row.body, row.ago, got, err, row.want)
		}
	}
}

// A Codex process is known before its first prompt names a session: the chat waiting on it is that session's,
// whatever else reports on the process, before or after.
func TestTheChatWaitingOnAProcessIsTheOneOfItsFirstSession(t *testing.T) {
	ctx := context.Background()
	host := proc.Process{PID: 42, Start: "9"}
	stand := Event{Kind: Refresh, Engine: "codex", SessionID: PendingSession("42-9"), HostPID: 42, HostStart: "9", Terminal: "tmux:/s:%4", Read: true}
	first := Event{Kind: Start, Engine: "codex", SessionID: "s1", Source: "startup", HostPID: 42, HostStart: "9"}
	for _, row := range []struct {
		name   string
		minted bool
		events []Event
		want   string // the session the one running chat ends on
	}{
		{"its first session", false, []Event{stand, first}, "s1"},
		{"a scan that read it before that session", false, []Event{stand, first, stand}, "s1"},
		{"a scan that comes after a hook", false, []Event{first, stand}, "s1"},
		{"one crosschat started", true, []Event{first}, "s1"},
		{"one crosschat started, scanned late", true, []Event{first, stand}, "s1"},
		{"a session told by a scan", false, []Event{stand, {Kind: Refresh, Engine: "codex", SessionID: "s1", HostPID: 42, HostStart: "9"}}, "s1"},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			id := ""
			if row.minted {
				c, err := r.Mint(ctx, Chat{Engine: "codex", Name: "dock"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Set(ctx, c.ChatID, Patch{Host: &host}); err != nil {
					t.Fatal(err)
				}
				id = c.ChatID
			}
			for i, e := range row.events {
				c, err := r.Record(ctx, e)
				if err != nil {
					t.Fatal(err)
				}
				if id == "" {
					id = c.ChatID
				}
				if c.ChatID != id {
					t.Errorf("event %d is of chat %s; want %s", i+1, c.ChatID, id)
				}
			}
			all, err := r.Running(ctx)
			if err != nil || len(all) != 1 || all[0].ChatID != id || all[0].SessionID != row.want {
				t.Fatalf("running chats = %+v, %v; want %s alone, on %s", all, err, id, row.want)
			}
		})
	}
	// A session on record goes on as its own chat, in the waiting one's place.
	r := openTemp(t)
	old := first
	old.HostPID, old.HostStart = 7, "1"
	known, err := r.Record(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Record(ctx, stand); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Record(ctx, first); err != nil || got.ChatID != known.ChatID || got.HostPID != 42 || got.Terminal != "tmux:/s:%4" {
		t.Errorf("a resumed session = %+v, %v; want chat %s on process 42 in its pane", got, err, known.ChatID)
	}
	if all, err := r.Running(ctx); err != nil || len(all) != 1 {
		t.Errorf("%d running chats after it, %v; want 1", len(all), err)
	}
}

// A process started for a new chat whose engine resumes or continues a session on record is that session's chat, in
// the new one's place and under its launch; the new one is no second chat, and a later /clear stays with the first.
func TestAStartThatResumesAKnownSessionLeavesOneChat(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	known, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s1", Name: "known", NameSource: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Record(ctx, Event{Kind: End, Engine: "claude", SessionID: "s1", Source: "exit"}); err != nil {
		t.Fatal(err)
	}
	minted, err := r.Mint(ctx, Chat{Engine: "claude", Terminal: "tmux:/s:%4", Launch: `{"bin":"/new"}`, Space: "lab"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Post(ctx, Mail{To: minted, Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.AddSchedule(ctx, Schedule{ToChat: minted.ChatID, FromChat: minted.ChatID, Body: "later", NextAt: 4102444800000}); err != nil {
		t.Fatal(err)
	}
	host := Event{Kind: Start, Engine: "claude", SessionID: "s1", Source: "resume", ChatID: minted.ChatID, HostPID: 42, HostStart: "9"}
	got, err := r.Record(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if got.ChatID != known.ChatID || got.Name != "known" || got.Terminal != "tmux:/s:%4" || got.Launch != `{"bin":"/new"}` || got.Space != "lab" || got.HostPID != 42 {
		t.Errorf("the resumed chat = %+v; want chat %s in the minted one's place", got, known.ChatID)
	}
	if mail, err := r.Claim(ctx, known.ChatID, ByHook); err != nil || len(mail) != 1 || mail[0].Body != "hello" {
		t.Errorf("mail of the resumed chat = %+v, %v; want the minted one's", mail, err)
	}
	if all, err := r.Schedules(ctx, false); err != nil || len(all) != 1 || all[0].ToChat != known.ChatID || all[0].FromChat != known.ChatID {
		t.Errorf("schedules of the resumed chat = %+v, %v; want the minted one's", all, err)
	}
	host.SessionID, host.Source = "s2", "clear"
	if got, err = r.Record(ctx, host); err != nil || got.ChatID != known.ChatID {
		t.Errorf("after /clear = %s, %v; want chat %s", got.ChatID, err, known.ChatID)
	}
	host.SessionID, host.Source = "s3", "startup"
	if got, err = r.Record(ctx, host); err != nil || got.ChatID == minted.ChatID {
		t.Errorf("a new session of that process = %s, %v; want no return of the replaced chat", got.ChatID, err)
	}
	if left, err := r.Get(ctx, minted.ChatID); err != nil || left.State != StateEnded || left.EndReason != "replaced" || left.KilledAt == 0 {
		t.Errorf("the minted chat = %+v, %v; want it ended as replaced and hidden", left, err)
	}
}

// A session read off its transcript as closed may have been resumed meanwhile.
func TestAStoredEndLeavesAHeldSessionRunning(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	live, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Record(ctx, Event{Kind: End, Engine: "claude", SessionID: "s", Source: "stored", Read: true})
	if err != nil || got.ChatID != live.ChatID || !got.Running() {
		t.Fatalf("Record = %+v, %v; want chat %s still running", got, err, live.ChatID)
	}
	if got, err = r.Record(ctx, Event{Kind: End, Engine: "claude", SessionID: "unseen", Source: "stored", Read: true}); err != nil || got.Running() {
		t.Fatalf("Record of an unseen session = %+v, %v; want it ended", got, err)
	}
}

// A restarted chat's old process may report its end after the new one reported
// its start; the chat runs on in the new one, until that one ends or is gone.
func TestALateEndOfTheProcessARestartReplacedLeavesTheChatRunning(t *testing.T) {
	ctx := context.Background()
	self, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	here, old := proc.Process{PID: os.Getpid(), Start: self}, proc.Process{PID: 4242, Start: "1"}
	for _, row := range []struct {
		name          string
		recorded, end proc.Process
		running       bool
	}{
		{"the old process's end", here, old, true},
		{"the end of an earlier process with the same pid", here, proc.Process{PID: here.PID, Start: self + "0"}, true},
		{"the chat's own end", here, here, false},
		{"an end that names no process", here, proc.Process{}, false},
		{"an end while the recorded process is gone", proc.Process{PID: here.PID, Start: self + "0"}, old, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			e := Event{Kind: Start, Engine: "codex", SessionID: "s", Source: "resume", HostPID: row.recorded.PID, HostStart: row.recorded.Start}
			if _, err := r.Record(ctx, e); err != nil {
				t.Fatal(err)
			}
			c, err := r.Record(ctx, Event{Kind: End, Engine: "codex", SessionID: "s", Source: "other", HostPID: row.end.PID, HostStart: row.end.Start})
			if err != nil || c.Running() != row.running {
				t.Fatalf("Record = %+v, %v; want running %v", c, err, row.running)
			}
			if row.running && (c.HostPID != row.recorded.PID || c.HostStart != row.recorded.Start) {
				t.Errorf("host = %d %s; want %d %s", c.HostPID, c.HostStart, row.recorded.PID, row.recorded.Start)
			}
		})
	}
}

// What was read as free to go may not be when it is taken, and a claim put
// back is the one its claimer took.
func TestAClaimAndItsReturnCheckTheRowAsItIsNow(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.Post(ctx, Mail{To: c, Body: "/compact"})
	if err != nil {
		t.Fatal(err)
	}
	ids, guard, err := r.claimable(ctx, c.ChatID, ByWake)
	if err != nil || len(ids) != 1 {
		t.Fatalf("claimable = %v, %v; want the command", ids, err)
	}
	if _, err := r.Record(ctx, Event{Kind: Prompt, Engine: "claude", SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.take(ctx, c.ChatID, ByWake, ids, guard); err != nil || len(got) != 0 {
		t.Fatalf("take after a turn began = %+v, %v; want nothing", got, err)
	}
	if _, err := r.Record(ctx, Event{Kind: Stop, Engine: "claude", SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	got, err := r.Claim(ctx, c.ChatID, ByWake)
	if err != nil || len(got) != 1 {
		t.Fatalf("Claim = %+v, %v", got, err)
	}
	if err := r.Defer(ctx, id, got[0].ClaimedAt-1, "late"); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(ctx, id, got[0].ClaimedAt-1, "late"); err != nil {
		t.Fatal(err)
	}
	if m, err := r.Message(ctx, id); err != nil || m.ClaimedAt != got[0].ClaimedAt {
		t.Fatalf("message after an expired claimer's Defer and Release = %+v, %v; want the claim kept", m, err)
	}
}

// A runner slot that cannot be freed is named; the next chat's is still tried
// and expired claims are still released.
func TestReapHostsGoesOnPastARunnerItCannotFree(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	db, err := sql.Open("sqlite", r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 2 {
		c, err := r.Mint(ctx, Chat{Engine: "claude", Hosting: HostingHeadless})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE chat SET runner_pid = ?, runner_start = ? WHERE chat_id = ?", os.Getpid(), start+"1", c.ChatID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ChatID)
	}
	pane, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "pane", HostPID: os.Getpid(), HostStart: start})
	if err != nil {
		t.Fatal(err)
	}
	mail, err := r.Send(ctx, pane, nil, "tester", "held", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE message SET claimed_at = 1, claimed_by = 'gone' WHERE rowid = ?", mail); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER stuck BEFORE UPDATE OF runner_pid ON chat BEGIN SELECT RAISE(FAIL, 'runner stuck'); END"); err != nil {
		t.Fatal(err)
	}
	err = r.ReapHosts(ctx)
	for _, id := range ids {
		if err == nil || !strings.Contains(err.Error(), "free the dead runner of chat "+id+": ") {
			t.Errorf("ReapHosts = %v; want the runner of %s named", err, id)
		}
	}
	m, err := r.Message(ctx, mail)
	if err != nil || m.ClaimedAt != 0 || m.FailedReason != "claim expired undelivered" {
		t.Fatalf("expired claim = %+v, %v; want released", m, err)
	}
}

// A write that fails on one chat ends neither the look at the terminals nor the others' reaping.
func TestReapGoesOnPastAChatItCannotClose(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	db, err := sql.Open("sqlite", r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	self, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	real := TerminalFor
	t.Cleanup(func() { TerminalFor = real })
	TerminalFor = func(terminal.Ref, proc.Process) (terminal.Backend, error) { return asked{}, nil }
	dead, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "dead host", HostPID: os.Getpid(), HostStart: self + "0"})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{dead.ChatID}
	for range 3 {
		c, err := r.Mint(ctx, Chat{Engine: "claude", Terminal: "fake:gone"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ChatID)
	}
	stuck := ids[:3]
	if _, err := db.Exec(fmt.Sprintf("CREATE TRIGGER stuck BEFORE UPDATE OF state ON chat WHEN old.chat_id IN ('%s') BEGIN SELECT RAISE(FAIL, 'chat stuck'); END", strings.Join(stuck, "','"))); err != nil {
		t.Fatal(err)
	}
	err = r.Reap(ctx)
	for _, id := range stuck {
		if want := "reap chat " + id + ": "; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Reap = %v; want it to name %q", err, want)
		}
	}
	c, err := r.Get(ctx, ids[3])
	if err != nil || c.State+" "+c.EndReason != "ended lost" {
		t.Errorf("the free chat after Reap = %q, %v; want %q", c.State+" "+c.EndReason, err, "ended lost")
	}
}

// A restart a worker is making is no pending order: a claim leaves it, and one
// asked behind it is claimed alone.
func TestClaimReloadLeavesTheRestartInFlight(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	flying := func() []int64 {
		t.Helper()
		found, err := r.InFlight(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var at []int64
		for _, o := range found {
			at = append(at, o.At)
		}
		return at
	}
	claim := func(want bool) {
		t.Helper()
		if _, claimed, err := r.ClaimReload(ctx, c.ChatID, 0); err != nil || claimed != want {
			t.Fatalf("ClaimReload = %v, %v; want %v", claimed, err, want)
		}
	}
	if _, err := r.SetReload(ctx, c.ChatID, ReloadOrder{At: 1}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.HoldReload(ctx, c.ChatID, 1, 1, "s", &OldPane{Terminal: "t"}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	claim(false)
	if got := flying(); !slices.Equal(got, []int64{1}) {
		t.Fatalf("in flight = %v; want the first", got)
	}
	if _, err := r.SetReload(ctx, c.ChatID, ReloadOrder{At: 2}); err != nil {
		t.Fatal(err)
	}
	claim(true)
	if got := flying(); !slices.Equal(got, []int64{1}) {
		t.Fatalf("in flight = %v; want the first still", got)
	}
}

// A then message no row may hold is named and passed over: the restart ends and
// the others are stored.
func TestFinishRestartPassesOverAMessageItCannotStore(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.SetReload(ctx, c.ChatID, ReloadOrder{At: 1}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.HoldReload(ctx, c.ChatID, 1, 1, "s", &OldPane{Terminal: "t"}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	err = r.FinishRestart(ctx, c.ChatID, 1, nil, []Mail{{To: c, Body: ""}, {To: c, Body: "two"}})
	if err == nil || !strings.Contains(err.Error(), "then message 1 of 2: message is empty") {
		t.Fatalf("FinishRestart = %v; want the refused message named", err)
	}
	msgs, err := r.Claim(ctx, c.ChatID, ByHook)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "two" {
		t.Fatalf("stored %d messages, %v; want the other one", len(msgs), err)
	}
	if _, ok, err := r.PendingReload(ctx, c.ChatID); err != nil || ok {
		t.Fatalf("order left = %v, %v; want none", ok, err)
	}
}
