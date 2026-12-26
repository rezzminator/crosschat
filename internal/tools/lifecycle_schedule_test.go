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
				if err := WorkReload(ctx, reg, old, true, fresh, row.hide, nil); err != nil {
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
	if err := WorkReload(ctx, reg, old, true, "", false, nil); err != nil {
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

// A reload --new that cannot mark the chat left behind still queues the then
// messages for the one that took its place.
func TestReloadNewQueuesTheThensWhenTheOldChatCannotBeMarked(t *testing.T) {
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
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TRIGGER stuck BEFORE UPDATE ON chat WHEN NEW.name LIKE '%(before --new)' BEGIN SELECT RAISE(ABORT, 'no mark'); END"); err != nil {
		t.Fatal(err)
	}
	_, err = run(t, reg, nil, "reload", `{"chat":"r","new":true,"then":["carry on"]}`)
	var queued int
	if serr := db.QueryRowContext(ctx, "SELECT count(*) FROM message WHERE body = 'carry on'").Scan(&queued); serr != nil {
		t.Fatal(serr)
	}
	expect(t, "reload", []any{err != nil && strings.Contains(err.Error(), "no mark"), queued}, []any{true, 1})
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
