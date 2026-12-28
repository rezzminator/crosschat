package registry

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

// thisProcess is the test's own process.
func thisProcess(t *testing.T) proc.Process {
	t.Helper()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return proc.Process{PID: os.Getpid(), Start: start}
}

// Every write that leaves a waker something to do rings the adapter of the
// chat it is for, and nothing else is signalled.
func TestWritesRingTheWakerOfTheirChat(t *testing.T) {
	ctx := context.Background()
	self := thisProcess(t)
	bell, sentinel := make(chan os.Signal, 64), make(chan os.Signal, 1)
	signal.Notify(bell, Bell)
	signal.Notify(sentinel, syscall.SIGUSR1)
	defer signal.Stop(bell)
	defer signal.Stop(sentinel)
	// flush returns once every signal sent before it has arrived.
	flush := func() {
		t.Helper()
		if err := proc.Signal(self.PID, self.Start, syscall.SIGUSR1); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sentinel:
		case <-time.After(10 * time.Second):
			t.Fatal("no sentinel signal within 10s")
		}
	}
	post := func(r *Registry, c Chat) error {
		_, err := r.Post(ctx, Mail{To: c, FromLabel: "tester", Body: "hello"})
		return err
	}
	event := func(kind Kind) func(*Registry, Chat) error {
		return func(r *Registry, _ Chat) error {
			_, err := r.Record(ctx, Event{Kind: kind, Engine: "claude", SessionID: "s"})
			return err
		}
	}
	due := func(r *Registry, c Chat) error {
		_, err := r.db.ExecContext(ctx, "INSERT INTO schedule(to_chat, body, next_at, created_at) VALUES (?, 'due', 1, 1)", c.ChatID)
		return err
	}
	for _, row := range []struct {
		name    string
		adapter proc.Process
		before  func(*Registry, Chat) error
		write   func(*Registry, Chat) error
		rings   bool
	}{
		{"mail", self, nil, post, true},
		{"a new schedule", self, nil, func(r *Registry, c Chat) error {
			_, err := r.AddSchedule(ctx, Schedule{ToChat: c.ChatID, Body: "later", NextAt: time.Now().Add(time.Hour).UnixMilli()})
			return err
		}, true},
		{"a schedule fired", self, due, func(r *Registry, _ Chat) error {
			_, err := r.FireDue(ctx, time.Now())
			return err
		}, true},
		{"no schedule due", self, nil, func(r *Registry, _ Chat) error {
			_, err := r.FireDue(ctx, time.Now())
			return err
		}, false},
		{"an op", self, nil, func(r *Registry, c Chat) error {
			short, cancel := context.WithTimeout(ctx, 20*time.Millisecond) // nobody answers it
			defer cancel()
			if err := r.Ask(short, c.ChatID, "rename", "x"); !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return nil
		}, true},
		{"a session started", self, nil, event(Start), true},
		{"a prompt", self, nil, event(Prompt), false},
		{"a turn's end", self, nil, event(Stop), false},
		{"mail to an ended chat", self, event(End), post, false},
		{"no adapter", proc.Process{}, nil, post, false},
		{"the adapter's pid reused", proc.Process{PID: self.PID, Start: self.Start + "1"}, nil, post, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", HostPID: self.PID, HostStart: self.Start})
			if err == nil && row.adapter.PID != 0 {
				err = r.Load(ctx, "claude", self, row.adapter)
			}
			if err == nil && row.before != nil {
				err = row.before(r, c)
			}
			if err != nil {
				t.Fatal(err)
			}
			flush()
			for len(bell) > 0 {
				<-bell
			}
			if err := row.write(r, c); err != nil {
				t.Fatal(err)
			}
			if row.rings {
				select {
				case <-bell:
				case <-time.After(10 * time.Second):
					t.Fatal("no bell within 10s")
				}
				return
			}
			flush()
			if len(bell) != 0 {
				t.Fatal("the bell rang; want it silent")
			}
		})
	}
}

// What a waker reads at rest: whether there is work now, whether mail of the
// chat waits, and when the next schedule fires.
func TestRestLookReadsWhatWaits(t *testing.T) {
	ctx := context.Background()
	self := thisProcess(t)
	const now = 1_000_000_000_000
	mail := func(columns string) string {
		return "INSERT INTO message(to_chat, body, created_at, " + columns
	}
	for _, row := range []struct {
		name, seed   string // seed's one argument is the chat
		quiet, waits bool
		next         int64
	}{
		{"nothing", "", true, false, 0},
		{"a schedule due now", "INSERT INTO schedule(to_chat, body, next_at, created_at) VALUES (?, 'x', 1000000000000, 1)", false, false, now},
		{"a schedule due in 1 ms", "INSERT INTO schedule(to_chat, body, next_at, created_at) VALUES (?, 'x', 1000000000001, 1)", true, false, now + 1},
		{"a schedule fired 30 days ago", "INSERT INTO schedule(to_chat, body, next_at, created_at) VALUES (?, 'x', 2592000000 - 1000000000000, 1)", false, false, 0},
		{"a schedule fired 1 ms later", "INSERT INTO schedule(to_chat, body, next_at, created_at) VALUES (?, 'x', 2592000000 - 1000000000001, 1)", true, false, 0},
		{"an op", "INSERT INTO op(chat_id, kind, created_at) VALUES (?, 'stop', 1)", false, false, 0},
		{"an op claimed", "INSERT INTO op(chat_id, kind, created_at, claimed_at) VALUES (?, 'stop', 1, 1)", true, false, 0},
		{"mail", mail("attempts) VALUES (?, 'x', 1, 0)"), false, true, 0},
		{"mail at its last attempt", mail("attempts) VALUES (?, 'x', 1, 4)"), false, true, 0},
		{"mail out of attempts", mail("attempts) VALUES (?, 'x', 1, 5)"), true, false, 0},
		{"mail claimed", mail("claimed_at) VALUES (?, 'x', 1, 1)"), true, false, 0},
		{"mail delivered", mail("delivered_at) VALUES (?, 'x', 1, 1)"), true, false, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", HostPID: self.PID, HostStart: self.Start})
			if err != nil {
				t.Fatal(err)
			}
			if row.seed != "" {
				if _, err := r.db.ExecContext(ctx, row.seed, c.ChatID); err != nil {
					t.Fatal(err)
				}
			}
			quiet, err := r.Quiet(ctx, "claude", self, time.UnixMilli(now))
			if err != nil || quiet != row.quiet {
				t.Errorf("Quiet = %v, %v; want %v", quiet, err, row.quiet)
			}
			waits, err := r.MailWaits(ctx, []string{"another", c.ChatID})
			if err != nil || waits != row.waits {
				t.Errorf("MailWaits = %v, %v; want %v", waits, err, row.waits)
			}
			next, err := r.NextDue(ctx)
			if err != nil || next != row.next {
				t.Errorf("NextDue = %d, %v; want %d", next, err, row.next)
			}
			// Another host's waker is held up only by a schedule, which any fires.
			elsewhere, err := r.Quiet(ctx, "claude", proc.Process{PID: self.PID, Start: self.Start + "1"}, time.UnixMilli(now))
			if want := row.quiet || row.waits || row.name == "an op"; err != nil || elsewhere != want {
				t.Errorf("Quiet of another host = %v, %v; want %v", elsewhere, err, want)
			}
		})
	}
	r := openTemp(t)
	if waits, err := r.MailWaits(ctx, nil); err != nil || waits {
		t.Errorf("MailWaits of no chat = %v, %v; want false", waits, err)
	}
}

// With nothing to do a waker takes no write lock: a writer holding it stops
// none of its reads.
func TestAnIdleLookOnlyReads(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	self := thisProcess(t)
	c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", HostPID: self.PID, HostStart: self.Start})
	if err != nil {
		t.Fatal(err)
	}
	other, err := Open(ctx, r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	writer, err := other.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer writer.ExecContext(ctx, "ROLLBACK")
	for name, look := range map[string]func() error{
		"FireDue":    func() error { _, err := r.FireDue(ctx, time.Now()); return err },
		"ClaimOps":   func() error { _, err := r.ClaimOps(ctx, []string{c.ChatID}); return err },
		"ReapHosts":  func() error { return r.ReapHosts(ctx) },
		"ReapShared": func() error { return r.ReapShared(ctx) },
		"Quiet":      func() error { _, err := r.Quiet(ctx, "claude", self, time.Now()); return err },
	} {
		if err := look(); err != nil {
			t.Errorf("%s while another process writes = %v; want nil", name, err)
		}
	}
}

// One waker's reap serves every other's for reapShare; a missing mark, or one
// from a clock since set back, never puts it off.
func TestReapSharedRunsOncePerShare(t *testing.T) {
	ctx := context.Background()
	self := thisProcess(t)
	now := time.UnixMilli(1_800_000_000_000)
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = time.Now })
	for _, row := range []struct {
		name  string
		age   time.Duration
		mark  bool
		state string
	}{
		{"no mark", 0, false, StateEnded},
		{"marked now", 0, true, StateIdle},
		{"marked 1 ms short of the share ago", reapShare - time.Millisecond, true, StateIdle},
		{"marked the share ago", reapShare, true, StateEnded},
		{"marked in the future", -time.Millisecond, true, StateEnded},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := openTemp(t)
			c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", HostPID: self.PID, HostStart: self.Start + "1"})
			if err != nil {
				t.Fatal(err)
			}
			mark := r.path + ".reaped"
			if _, err := os.Stat(mark); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("mark before any shared reap: %v; want none", err)
			}
			if row.mark {
				at := now.Add(-row.age)
				if err := errors.Join(os.WriteFile(mark, nil, 0o600), os.Chtimes(mark, at, at)); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.ReapShared(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := r.Get(ctx, c.ChatID)
			if err != nil || got.State != row.state {
				t.Errorf("chat of a dead host = %q, %v; want %q", got.State, err, row.state)
			}
			info, err := os.Stat(mark)
			if err != nil {
				t.Fatal(err)
			}
			if row.mark && row.state == StateEnded && !info.ModTime().Equal(now) {
				t.Errorf("mark after the reap at %v; want %v", info.ModTime(), now)
			}
		})
	}
}

// The stamp moves with a write of any process and with nothing else.
func TestStampMovesWithAWrite(t *testing.T) {
	ctx := context.Background()
	r := openTemp(t)
	other, err := Open(ctx, r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	self := thisProcess(t)
	c, err := r.Record(ctx, Event{Kind: Start, Engine: "claude", SessionID: "s", HostPID: self.PID, HostStart: self.Start})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name  string
		act   func() error
		moves bool
	}{
		{"nothing", func() error { return nil }, false},
		{"an idle look", func() error {
			_, err := other.Quiet(ctx, "claude", self, time.Now())
			return errors.Join(err, other.ReapHosts(ctx))
		}, false},
		{"mail from another process", func() error {
			_, err := other.Post(ctx, Mail{To: c, FromLabel: "tester", Body: "hello"})
			return err
		}, true},
		{"the log folded into the database", func() error {
			_, err := other.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
			return err
		}, true},
	} {
		before, err := r.Stamp()
		if err != nil {
			t.Fatal(err)
		}
		if err := row.act(); err != nil {
			t.Fatal(err)
		}
		if after, err := r.Stamp(); err != nil || (after != before) != row.moves {
			t.Errorf("%s: stamp %+v, then %+v, %v; want moved=%v", row.name, before, after, err, row.moves)
		}
	}
	gone := &Registry{path: r.path + ".none"}
	if _, err := gone.Stamp(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stamp of no database = %v; want %v", err, fs.ErrNotExist)
	}
}
