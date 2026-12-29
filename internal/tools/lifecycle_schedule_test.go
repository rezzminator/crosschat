package tools

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/rezzminator/crosschat/internal/proc"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/registry"
)

// scheduled gives old one schedule of every sort, plus two that are not its own, and returns the
// reader of every row as "id to from body next every wake".
func scheduled(t *testing.T, reg *registry.Registry, old, other string) func() []string {
	t.Helper()
	ctx := context.Background()
	add := func(s registry.Schedule) {
		t.Helper()
		if _, err := reg.AddSchedule(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	add(registry.Schedule{ToChat: old, FromChat: old, Body: "fired", NextAt: 1})
	if _, err := reg.FireDue(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	next := time.Now().Add(time.Hour).UnixMilli()
	add(registry.Schedule{ToChat: old, FromChat: old, Body: "weekly", NextAt: next, EveryMS: 604800000, Wake: true})
	add(registry.Schedule{ToChat: old, FromChat: other, Body: "once", NextAt: next + 1})
	add(registry.Schedule{ToChat: other, FromChat: old, Body: "set for another", NextAt: next + 2, Wake: true})
	add(registry.Schedule{ToChat: other, FromChat: other, Body: "another's", NextAt: next + 3})
	return func() []string {
		t.Helper()
		all, err := reg.Schedules(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		for _, s := range all {
			rows = append(rows, fmt.Sprintf("%d %s %s %s %d %d %v", s.ID, s.ToChat, s.FromChat, s.Body, s.NextAt, s.EveryMS, s.Wake))
		}
		return rows
	}
}

// moved is rows as they read once fresh took old's place: the two still to fire for old are fresh's.
func moved(rows []string, old, fresh string) []string {
	out := append([]string(nil), rows...)
	for i, row := range out {
		f := strings.SplitN(row, " ", 4)
		switch {
		case strings.HasPrefix(f[3], "weekly "):
			out[i] = strings.Join([]string{f[0], fresh, fresh, f[3]}, " ")
		case strings.HasPrefix(f[3], "once "):
			out[i] = strings.Join([]string{f[0], fresh, f[2], f[3]}, " ")
		}
	}
	return out
}

func TestAReplacedChatsSchedulesFollowItsSuccessor(t *testing.T) {
	for _, row := range []struct {
		name                    string
		headless, stopped, hide bool
		broken                  bool // the move fails
	}{
		{name: "pane"},
		{name: "pane hidden", hide: true},
		{name: "headless", headless: true},
		{name: "headless hidden", headless: true, hide: true},
		{name: "stopped pane", stopped: true},
		{name: "pane, the move fails", broken: true},
		{name: "headless, the move fails", headless: true, broken: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "crosschat.db")
			reg, err := registry.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { reg.Close() })
			withFakes(t, &fakeTerminal{screen: emptyInput})
			terminal := ""
			if row.headless {
				terminal = `,"terminal":"none"`
			}
			for _, name := range []string{"r", "other"} {
				if _, err := run(t, reg, nil, "new", `{"name":"`+name+`","directory":"/work/r","bin":"/opt/claude"`+terminal+`}`); err != nil {
					t.Fatal(err)
				}
			}
			old := byName(t, reg, "r").ChatID
			if row.stopped {
				if _, err := run(t, reg, nil, "end", `{"chat":"r"}`); err != nil {
					t.Fatal(err)
				}
			}
			read := scheduled(t, reg, old, byName(t, reg, "other").ChatID)
			before := read()
			if row.broken {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.ExecContext(ctx, "CREATE TRIGGER stuck BEFORE UPDATE OF to_chat ON schedule BEGIN SELECT RAISE(ABORT, 'no move'); END"); err != nil {
					t.Fatal(err)
				}
			}
			res, err := run(t, reg, nil, "reload", fmt.Sprintf(`{"chat":"r","new":true,"force":true,"hide":%v}`, row.hide))
			if err != nil {
				t.Fatal(err)
			}
			fresh := res.Data.(launchData).ChatID
			inPane := !row.headless && !row.stopped
			if inPane {
				if err := WorkReload(ctx, reg, old); err != nil {
					t.Fatal(err)
				}
			}
			left, err := reg.Get(ctx, old)
			expect(t, "the chat left behind", []any{left.State, left.EndReason, err}, []any{"ended", "replaced", nil})
			if !row.broken {
				expect(t, "schedules", read(), moved(before, old, fresh))
				return
			}
			expect(t, "schedules", read(), before)
			report := "the schedules of chat " + old + " did NOT move to chat " + fresh + ": "
			if !inPane && !(strings.Contains(res.Text, "; "+report) && strings.Contains(res.Text, "no move")) {
				t.Errorf("reload answered %q; want %q and its cause", res.Text, report)
			}
			dir, err := paths.LogDir()
			if err != nil {
				t.Fatal(err)
			}
			logs, err := filepath.Glob(filepath.Join(dir, "*"))
			if err != nil {
				t.Fatal(err)
			}
			said := 0
			for _, log := range logs {
				raw, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.Contains(line, report) && strings.Contains(line, "no move") {
						said++
					}
				}
			}
			expect(t, "log lines naming both chats and the cause in "+dir, said, 1)
		})
	}
}

// Only a chat that takes another's place takes its schedules.
func TestReloadSwitchAndBranchLeaveSchedulesAlone(t *testing.T) {
	reg, chats := fleet(t)
	ctx := context.Background()
	withFakes(t, &fakeTerminal{screen: emptyInput})
	if _, err := run(t, reg, nil, "new", `{"name":"r","directory":"/work/r","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	old, alpha := byName(t, reg, "r").ChatID, chats["alpha"].ChatID
	read := scheduled(t, reg, old, alpha)
	before := read()
	if _, err := run(t, reg, nil, "reload", `{"chat":"r","force":true}`); err != nil {
		t.Fatal(err)
	}
	if err := WorkReload(ctx, reg, old); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, reg, nil, "switch", `{"chat":"r"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, reg, nil, "branch", `{"chat":"`+alpha+`","name":"b","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	expect(t, "schedules", read(), before)
}

// A reload --new that fails once the successor is made names it, and the same
// reload again finishes with that one, queueing no then message twice.
func TestReloadNewThatFailedHalfwayIsFinishedByTheNextOne(t *testing.T) {
	for _, tc := range []struct{ name, trigger, says, queued string }{
		{"the old chat cannot be marked", "BEFORE UPDATE ON chat WHEN NEW.name LIKE '%(before --new)'", "no mark", "carry on 0,two 1"},
		{"the successor cannot be named", "BEFORE UPDATE ON chat WHEN NEW.name = 'r' AND OLD.name = ''", "no mark", "carry on 0,two 1"},
		{"a then message cannot be queued", "BEFORE INSERT ON message WHEN NEW.body = 'two'", "then message 2 of 2", ""},
		{"the order cannot note the then messages", "BEFORE UPDATE ON reload WHEN NEW.body LIKE '%\"then\":%'", "no mark", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "crosschat.db")
			reg, err := registry.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { reg.Close() })
			withFakes(t, nil)
			if _, err := run(t, reg, nil, "new", `{"name":"r","directory":"/work/r","bin":"/opt/claude","terminal":"none"}`); err != nil {
				t.Fatal(err)
			}
			old := byName(t, reg, "r")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, "CREATE TRIGGER stuck "+tc.trigger+" BEGIN SELECT RAISE(ABORT, 'no mark'); END"); err != nil {
				t.Fatal(err)
			}
			read := func(query string) (out string) {
				t.Helper()
				if err := db.QueryRowContext(ctx, query).Scan(&out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			queued := func() string {
				return read("SELECT coalesce(group_concat(body || ' ' || after_id), '') FROM (SELECT body, after_id FROM message ORDER BY message_id)")
			}
			chat := `{"chat":"r","new":true,"then":["carry on","two"]}`
			_, err = run(t, reg, nil, "reload", chat)
			fresh := read("SELECT chat_id FROM chat WHERE chat_id != '" + old.ChatID + "'")
			expect(t, "the failed reload", []any{strings.Contains(errText(err), tc.says), strings.Contains(errText(err), fresh)}, []any{true, true})
			expect(t, "queued by the failed reload", queued(), tc.queued)
			if _, err := db.ExecContext(ctx, "DROP TRIGGER stuck"); err != nil {
				t.Fatal(err)
			}
			if tc.name == "the successor cannot be named" { // no chat is called r now
				chat = strings.Replace(chat, `"r"`, `"`+fresh+`"`, 1)
			}
			res, err := run(t, reg, nil, "reload", chat)
			if err != nil {
				t.Fatal(err)
			}
			expect(t, "the chat that runs", res.Data.(launchData).ChatID, fresh)
			expect(t, "chats", read("SELECT count(*) FROM chat"), "2")
			expect(t, "queued", queued(), "carry on 0,two 1")
			got, err := reg.Get(ctx, old.ChatID)
			expect(t, "the old chat", []any{got.Name, got.EndReason, err}, []any{"r (before --new)", "replaced", nil})
			expect(t, "the successor's name", byName(t, reg, "r").ChatID, fresh)
			// Finished is finished: the next one makes a chat of its own.
			if res, err = run(t, reg, nil, "reload", `{"chat":"r","new":true}`); err != nil {
				t.Fatal(err)
			}
			expect(t, "a later reload made a new chat", []any{res.Data.(launchData).ChatID != fresh, read("SELECT count(*) FROM chat")}, []any{true, "3"})
		})
	}
}

// An old chat opened in a pane again went its own way: the successor of its
// unfinished reload --new is not taken up again.
func TestAHalfReloadIsLeftOnceTheOldChatRunsInAPane(t *testing.T) {
	reg, chats := fleet(t)
	ctx := context.Background()
	made, err := reg.Mint(ctx, registry.Chat{Engine: "claude", Directory: "/work", Hosting: registry.HostingHeadless})
	if err != nil {
		t.Fatal(err)
	}
	old := chats["alpha"]
	if _, err := reg.SetReload(ctx, old.ChatID, registry.ReloadOrder{New: made.ChatID, Half: true, Taken: true, At: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		hosting string
		taken   string
	}{{registry.HostingHeadless, made.ChatID}, {registry.HostingPane, ""}} {
		old.Hosting = tc.hosting
		_, half, err := halfReplaced(ctx, reg, old)
		expect(t, fmt.Sprintf("successor taken up, old chat %v", tc.hosting), []any{half.New, err}, []any{tc.taken, nil})
	}
}

// A receiver whose address cannot be formed hides no schedule.
func TestScheduleLsShowsEveryRow(t *testing.T) {
	for _, tc := range []struct{ name, broken string }{
		{"the receiver's record cannot be read", "s-first"},
		{"the record of a chat with a like id cannot be read", "s-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, chats := fleet(t)
			ctx := context.Background()
			withFakes(t, nil)
			ids := map[string]string{}
			for _, s := range []string{"s-first", "s-other"} {
				c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: s})
				if err != nil {
					t.Fatal(err)
				}
				ids[s] = c.ChatID
			}
			next := time.Now().Add(time.Hour).UnixMilli()
			for _, s := range []registry.Schedule{{ToChat: ids["s-first"], Body: "first", NextAt: next}, {ToChat: chats["beta"].ChatID, Body: "second", NextAt: next + 1}} {
				if _, err := reg.AddSchedule(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			db, err := sql.Open("sqlite", reg.Path())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, "UPDATE chat SET born_at = 'unreadable' WHERE chat_id = ?", ids[tc.broken]); err != nil {
				t.Fatal(err)
			}
			res, err := run(t, reg, nil, "schedule", `{"action":"ls"}`)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(res.Text, "\n")
			if len(lines) != 2 {
				t.Fatalf("schedule ls = %q; want 2 lines", res.Text)
			}
			expect(t, "the row with no address", []any{strings.HasPrefix(lines[0], "1\t"+ids["s-first"]+"\t"), strings.Contains(lines[0], "\tfirst\taddress unknown: ")}, []any{true, true})
			expect(t, "the other row", []any{strings.HasPrefix(lines[1], "2\tbeta\t"), strings.HasSuffix(lines[1], "\tsecond")}, []any{true, true})
		})
	}
}

// A message already stored is not failed by a check made after it.
func TestCallKeepsTheMessageWhenItCannotTellWhetherTheChatIsReached(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crosschat.db")
	reg, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	withFakes(t, nil)
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s-alpha", Name: "alpha", NameSource: "user", HostPID: os.Getpid(), HostStart: start}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The check fails only once the message is stored and its turns were seen to.
	dropped := make(chan error, 1)
	go func() {
		for stored, i := 0, 0; stored == 0 && i < 2000; i++ {
			if err := db.QueryRowContext(ctx, "SELECT count(*) FROM message").Scan(&stored); err != nil {
				dropped <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
		_, err := db.ExecContext(ctx, "DROP TABLE adapter")
		dropped <- err
	}()
	res, err := run(t, reg, nil, "call", `{"to":"alpha","message":"hi","wait":2}`)
	if derr := <-dropped; derr != nil {
		t.Fatal(derr)
	}
	d, _ := res.Data.(callData)
	expect(t, "call", []any{errText(err), d.MessageID, d.Delivery, strings.Contains(d.Reason, "could not be checked")}, []any{"", 1, "queued", true})
}
