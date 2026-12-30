package registry

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

func TestOpenMigratesASchema1Database(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state", "crosschat.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO meta(key, value) VALUES ('schema', '1'); INSERT INTO chat(chat_id, engine, session_id, origin, state, born_at, updated_at) VALUES ('c1', 'claude', 's1', 'started', 'idle', 1, 1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	r, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if n, err := r.Schema(ctx); err != nil || n != 6 {
		t.Fatalf("Schema() after migrating %s = %d, %v; want 6", path, n, err)
	}
	c, err := r.Get(ctx, "c1")
	if err != nil || c.Hosting != "pane" || c.Terminal != "" || c.KillAt != 0 || c.KilledAt != 0 {
		t.Fatalf("migrated chat = hosting %q terminal %q kill %d, %v; want pane, '', 0", c.Hosting, c.Terminal, c.KillAt, err)
	}
}

func TestMintedChatBindsToTheFirstEventOfItsProcess(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name        string
		event       Event
		wantBound   bool
		wantSession string
	}{
		{"start binds", Event{Kind: Start, Engine: "claude", SessionID: "s1", Source: "startup"}, true, "s1"},
		{"prompt binds", Event{Kind: Prompt, Engine: "claude", SessionID: "s1", Prompt: "hi"}, true, "s1"},
		{"stop does not bind", Event{Kind: Stop, Engine: "claude", SessionID: "s1"}, false, "pending:"},
		{"another engine does not bind", Event{Kind: Start, Engine: "codex", SessionID: "s1"}, false, "pending:"},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			minted, err := r.Mint(ctx, Chat{Engine: "claude", Name: "wo:rker", Directory: "/w", Hosting: HostingHeadless, Launch: `{"bin":"/b"}`})
			if err != nil {
				t.Fatal(err)
			}
			if minted.SessionID != "pending:"+minted.ChatID || minted.Origin != "created" || minted.State != "idle" || minted.Name != "worker" || minted.NameSource != "user" {
				t.Fatalf("minted = %+v; want pending session, created, idle, name worker by user", minted)
			}
			e := row.event
			e.ChatID = minted.ChatID
			got, err := r.Record(ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			if bound := got.ChatID == minted.ChatID; bound != row.wantBound {
				t.Fatalf("event bound to the minted chat = %v; want %v", bound, row.wantBound)
			}
			again, err := r.Get(ctx, minted.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			want := row.wantSession
			if want == "pending:" {
				want += minted.ChatID
			}
			if again.SessionID != want {
				t.Fatalf("minted chat session = %q; want %q", again.SessionID, want)
			}
			if row.wantBound {
				if got := chain(t, r, minted.ChatID); strings.Join(got, " ") != "pending:"+minted.ChatID+"<|created s1<pending:"+minted.ChatID+"|"+sessionSource(e) {
					t.Fatalf("chain = %q", got)
				}
			}
		})
	}
}

func TestRecordKeepsHeadlessChatsAndStoresWaitsErrorsAndTerminals(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name      string
		hosting   string
		events    []Event
		wantState string
		wantWait  string
		wantError string
		wantTerm  string
	}{
		{"headless turn end leaves idle", HostingHeadless, []Event{{Kind: Prompt}, {Kind: End, Source: "other"}}, "idle", "", "", ""},
		{"headless turn end after an end stays ended", HostingHeadless, []Event{{Kind: End, Source: "ended"}, {Kind: End, Source: "other"}}, "ended", "", "", ""},
		{"headless kill ends", HostingHeadless, []Event{{Kind: End, Source: "killed"}}, "ended", "", "", ""},
		{"headless end ends", HostingHeadless, []Event{{Kind: End, Source: "ended"}}, "ended", "", "", ""},
		{"pane end ends", HostingPane, []Event{{Kind: End, Source: "other"}}, "ended", "", "", ""},
		{"waiting stores what for", HostingPane, []Event{{Kind: Refresh, State: "waiting", WaitingFor: "permission: Bash"}}, "waiting", "permission: Bash", "", ""},
		{"leaving waiting clears it", HostingPane, []Event{{Kind: Refresh, State: "waiting", WaitingFor: "permission"}, {Kind: Refresh, State: "busy"}}, "busy", "", "", ""},
		{"turn error idles", HostingPane, []Event{{Kind: Prompt}, {Kind: Stop, Error: "rate limited"}}, "idle", "", "rate limited", ""},
		{"terminal stored", HostingPane, []Event{{Kind: Prompt, Terminal: "tmux:/s:%1"}, {Kind: Stop}}, "idle", "", "", "tmux:/s:%1"},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			minted, err := r.Mint(ctx, Chat{Engine: "claude", Hosting: row.hosting})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", ChatID: minted.ChatID}); err != nil {
				t.Fatal(err)
			}
			for _, e := range row.events {
				e.Engine, e.SessionID = "claude", "s"
				if _, err := r.Record(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			c, err := r.Get(ctx, minted.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			if c.State != row.wantState || c.WaitingFor != row.wantWait || c.LastError != row.wantError || c.Terminal != row.wantTerm || (row.wantError != "") != (c.LastErrorAt > 0) {
				t.Fatalf("chat = state %q waiting %q error %q at %d terminal %q; want %q %q %q %q", c.State, c.WaitingFor, c.LastError, c.LastErrorAt, c.Terminal, row.wantState, row.wantWait, row.wantError, row.wantTerm)
			}
		})
	}
}

func TestSetKillAndRunnerSlots(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	c, err := r.Mint(ctx, Chat{Engine: "claude", Hosting: HostingHeadless})
	if err != nil {
		t.Fatal(err)
	}
	kill, space := int64(5), "work"
	if got, err := r.Set(ctx, c.ChatID, Patch{KillAt: &kill, Space: &space}); err != nil || got.KillAt != 5 || got.Space != "work" {
		t.Fatalf("Set = kill %d space %q, %v; want 5 work", got.KillAt, got.Space, err)
	}
	if _, err := r.Set(ctx, "nope", Patch{Space: &space}); err == nil || err.Error() != "set chat nope: no such chat" {
		t.Fatalf("Set(unknown) = %v; want set chat nope: no such chat", err)
	}
	for i, want := range []bool{true, false} {
		if _, got, err := r.ClaimKill(ctx, c.ChatID); err != nil || got != want {
			t.Fatalf("ClaimKill #%d = %v, %v; want %v", i+1, got, err, want)
		}
	}
	self := os.Getpid()
	selfStart, err := proc.Start(self)
	if err != nil {
		t.Fatal(err)
	}
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name  string
		pid   int
		start string
		want  bool
	}{
		{"a free slot", self, selfStart, true},
		{"the holder again", self, selfStart, true},
		{"held by a live runner", dead.Process.Pid, "x", false},
	} {
		if got, err := r.ClaimRunner(ctx, c.ChatID, step.pid, step.start); err != nil || got != step.want {
			t.Fatalf("ClaimRunner %s = %v, %v; want %v", step.name, got, err, step.want)
		}
	}
	// Mail waiting on an earlier message's turn gives a turn nothing to take.
	if err := r.ReleaseRunner(ctx, c.ChatID, self); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Post(ctx, Mail{To: c, Body: "held", AfterID: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Runnable(ctx, c.ChatID); err != nil || len(got) != 0 {
		t.Fatalf("Runnable with only mail held behind an earlier turn = %d, %v; want none", len(got), err)
	}
	if got, err := r.ClaimRunner(ctx, c.ChatID, self, selfStart); err != nil || !got {
		t.Fatalf("ClaimRunner again = %v, %v; want true", got, err)
	}
	if _, err := r.Post(ctx, Mail{To: c, Body: "hi"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Runnable(ctx, c.ChatID); err != nil || len(got) != 0 {
		t.Fatalf("Runnable with a live runner = %d, %v; want none", len(got), err)
	}
	if err := r.ReleaseRunner(ctx, c.ChatID, self); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Runnable(ctx, c.ChatID); err != nil || len(got) != 1 || got[0].ChatID != c.ChatID {
		t.Fatalf("Runnable after release = %v, %v; want [%s]", got, err, c.ChatID)
	}
	// A dead runner holding a busy chat: Reap frees it and stores why.
	if _, err := r.Record(ctx, Event{Kind: Prompt, Engine: "claude", SessionID: "s", ChatID: c.ChatID}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec("UPDATE chat SET runner_pid = ?, runner_start = 'gone', host_pid = ?, host_start = 'gone' WHERE chat_id = ?", dead.Process.Pid, dead.Process.Pid, c.ChatID); err != nil {
		t.Fatal(err)
	}
	if err := r.Reap(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := r.Get(ctx, c.ChatID)
	if err != nil || got.State != "idle" || got.RunnerPID != 0 || got.LastError != "turn process died" {
		t.Fatalf("reaped headless chat = state %q runner %d error %q, %v; want idle, 0, turn process died", got.State, got.RunnerPID, got.LastError, err)
	}
}

func TestFireDueAtTheBoundary(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	c, err := r.Mint(ctx, Chat{Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	once, err := r.AddSchedule(ctx, Schedule{ToChat: c.ChatID, Body: "once", NextAt: 1000})
	if err != nil {
		t.Fatal(err)
	}
	every, err := r.AddSchedule(ctx, Schedule{ToChat: c.ChatID, Body: "every", NextAt: 1000, EveryMS: 300})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		now       int64
		wantChats int
		wantNext  []int64 // next_at of the schedules left
	}{
		{999, 0, []int64{1000, 1000}},
		{1000, 1, []int64{1300}},
		{1001, 0, []int64{1300}},
		{1900, 1, []int64{2200}},
	} {
		got, err := r.FireDue(ctx, time.UnixMilli(step.now))
		if err != nil || len(got) != step.wantChats {
			t.Fatalf("FireDue(%d) = %v, %v; want %d chats", step.now, got, err, step.wantChats)
		}
		left, err := r.Schedules(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		var next []int64
		for _, s := range left {
			next = append(next, s.NextAt)
		}
		if len(next) != len(step.wantNext) || next[0] != step.wantNext[0] {
			t.Fatalf("after FireDue(%d) schedules next at %v; want %v", step.now, next, step.wantNext)
		}
	}
	// The once schedule stays, its fire time negated, for 30 days.
	for _, step := range []struct {
		now  int64
		want int
	}{{1000 + firedKeptMS - 1, 2}, {1000 + firedKeptMS, 1}} {
		if _, err := r.db.ExecContext(ctx, "UPDATE schedule SET next_at = ? WHERE schedule_id = ?", step.now+1, every); err != nil {
			t.Fatal(err)
		}
		if _, err := r.FireDue(ctx, time.UnixMilli(step.now)); err != nil {
			t.Fatal(err)
		}
		all, err := r.Schedules(ctx, true)
		if err != nil || len(all) != step.want || len(all) == 2 && (all[0].ID != once || all[0].NextAt != -1000) {
			t.Fatalf("at %d all schedules = %+v, %v; want %d", step.now, all, err, step.want)
		}
	}
	mail, err := r.Claim(ctx, c.ChatID, ByHook)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, m := range mail {
		seen = append(seen, m.Body+"|"+m.FromLabel)
		if m.ScheduleID != once && m.ScheduleID != every {
			t.Fatalf("message %d schedule id %d; want %d or %d", m.ID, m.ScheduleID, once, every)
		}
	}
	want := "once|schedule #1 every|schedule #2 every|schedule #2"
	if strings.Join(seen, " ") != want {
		t.Fatalf("fired mail = %q; want %q", strings.Join(seen, " "), want)
	}
	if err := r.RemoveSchedule(ctx, every); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveSchedule(ctx, every); err == nil || err.Error() != "remove schedule 2: no such schedule" {
		t.Fatalf("RemoveSchedule(gone) = %v; want remove schedule 2: no such schedule", err)
	}
}

func TestOpsRoundTrip(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	defer func(d time.Duration) { askTimeout = d }(askTimeout)
	askTimeout = 2 * time.Second
	c, err := r.Mint(ctx, Chat{Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name    string
		perform func(Op) error // nil: no waker
		want    string
	}{
		{"done", func(Op) error { return nil }, ""},
		{"failed", func(o Op) error { return &opError{"cannot " + o.Kind + " " + o.Arg} }, "cannot rename x"},
		{"no waker", nil, "op rename: the waker of chat " + c.ChatID + " did not answer in 2s"},
	} {
		t.Run(row.name, func(t *testing.T) {
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				for row.perform != nil {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
					}
					ops, err := r.ClaimOps(ctx, []string{c.ChatID})
					if err != nil {
						t.Error(err)
						return
					}
					for _, o := range ops {
						if err := r.FinishOp(ctx, o.ID, row.perform(o)); err != nil {
							t.Error(err)
						}
					}
				}
			}()
			err := r.Ask(ctx, c.ChatID, "rename", "x")
			close(stop)
			<-done
			if got := errText(err); got != row.want {
				t.Fatalf("Ask = %q; want %q", got, row.want)
			}
		})
	}
	if ops, err := r.ClaimOps(ctx, []string{c.ChatID}); err != nil || len(ops) != 0 {
		t.Fatalf("ClaimOps after a withdrawn op = %v, %v; want none", ops, err)
	}
	// A caller giving up withdraws its op too: no later waker performs it.
	gone, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	err = r.Ask(gone, c.ChatID, "stop", "")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ask past its context = %v; want %v", err, context.DeadlineExceeded)
	}
	if ops, err := r.ClaimOps(ctx, []string{c.ChatID}); err != nil || len(ops) != 0 {
		t.Fatalf("ClaimOps after a cancelled Ask = %v, %v; want none", ops, err)
	}
	if err := r.Ask(ctx, c.ChatID, "dance", ""); errText(err) != `op: unknown kind "dance"` {
		t.Fatalf("Ask(dance) = %v", err)
	}
}

// A stop ends the process that hosts its waker, so a claimed stop is done once
// that process is gone; every other op, and every other state, is as before.
func TestAskStopOfAnEndedProcess(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	defer func(d time.Duration) { askTimeout = d }(askTimeout)
	askTimeout = 2 * time.Second
	for _, row := range []struct {
		name, kind   string
		claim, end   bool
		refuse       error
		want, stored string // "{id}" in want is the chat's id
	}{
		{"claimed, process ended", "stop", true, true, nil, "", ""},
		{"claimed, process alive", "stop", true, false, nil, "op stop: the waker of chat {id} took it but did not finish in 2s", ""},
		{"unclaimed, process ended", "stop", false, true, nil, "op stop: the waker of chat {id} did not answer in 2s", "withdrawn: no waker answered"},
		{"refused", "stop", true, false, &opError{"/exit: refused"}, "/exit: refused", "/exit: refused"},
		{"another kind, process ended", "rename", true, true, nil, "op rename: the waker of chat {id} took it but did not finish in 2s", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			child := exec.Command("sleep", "30")
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			end := sync.OnceFunc(func() { _ = child.Process.Kill(); _ = child.Wait() })
			defer end()
			start, err := proc.Start(child.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: row.name, HostPID: child.Process.Pid, HostStart: start})
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			asked := make(chan error, 1)
			go func() { asked <- r.Ask(ctx, c.ChatID, row.kind, "") }()
			var ops []Op
			for row.claim && len(ops) == 0 && time.Since(began) < time.Second {
				if ops, err = r.ClaimOps(ctx, []string{c.ChatID}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if row.claim && len(ops) != 1 {
				t.Fatalf("claimed %v; want the one op", ops)
			}
			if row.end {
				end()
			}
			if row.refuse != nil {
				if err := r.FinishOp(ctx, ops[0].ID, row.refuse); err != nil {
					t.Fatal(err)
				}
			}
			want := strings.ReplaceAll(row.want, "{id}", c.ChatID)
			if got := errText(<-asked); got != want {
				t.Fatalf("Ask = %q; want %q", got, want)
			}
			if took := time.Since(began); want == "" && took >= time.Second {
				t.Fatalf("Ask took %s; want well under %s", took, askTimeout)
			}
			var done int64
			var stored string
			if err := r.db.QueryRowContext(ctx, "SELECT done_at, error FROM op WHERE chat_id = ?", c.ChatID).Scan(&done, &stored); err != nil {
				t.Fatal(err)
			}
			// only a claimed op nobody finished stays open
			open := row.claim && row.want != "" && row.refuse == nil
			if stored != row.stored || (done == 0) != open {
				t.Fatalf("op row done_at %d, error %q; want open %v, error %q", done, stored, open, row.stored)
			}
		})
	}
}

type opError struct{ s string }

func (e *opError) Error() string { return e.s }

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Schema 6 widens what the engine column takes. The rows of a schema 5 file stay, and a connection that had it open
// reads the new rule.
func TestOpenLetsAnOlderDatabaseHoldOmpChats(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crosschat.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for i, m := range migrations[:5] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("schema %d: %v", i+1, err)
		}
	}
	const insert = "INSERT INTO chat(chat_id, engine, session_id, origin, state, born_at, updated_at) VALUES (?, ?, ?, 'started', 'idle', 1, 1)"
	if _, err := db.Exec("INSERT INTO meta(key, value) VALUES ('schema', '5')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(insert, "c1", "opencode", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(insert, "c0", "omp", "s0"); err == nil {
		t.Fatal("schema 5 took an omp chat; the migration proves nothing")
	}
	r, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if c, err := r.Record(ctx, Event{Kind: Start, Engine: "omp", SessionID: "s2"}); err != nil || c.Engine != "omp" {
		t.Fatalf("Record of an omp chat = %+v, %v", c, err)
	}
	if c, err := r.Get(ctx, "c1"); err != nil || c.Engine != "opencode" || c.SessionID != "s1" {
		t.Fatalf("the older chat = %+v, %v; want it unchanged", c, err)
	}
	if _, err := db.Exec(insert, "c3", "omp", "s3"); err != nil {
		t.Errorf("an omp chat over the connection open since before: %v", err)
	}
	if _, err := db.Exec(insert, "c4", "paint", "s4"); err == nil {
		t.Error("the engine rule is gone: a chat of engine paint was taken")
	}
	var sound string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&sound); err != nil || sound != "ok" {
		t.Errorf("integrity_check = %q, %v", sound, err)
	}
}
