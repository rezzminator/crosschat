package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestStartRunsTheWorkEntryDetachedIntoItsLog(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "crosschat")
	if err := testjail.WriteExecutable(bin, []byte("#!/bin/sh\necho \"args=$*\"\necho oops >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSCHAT_WORKER_BIN", bin)
	if err := Start(context.Background(), "turn", "--chat", "c1"); err != nil {
		t.Fatal(err)
	}
	dir, err := paths.LogDir()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "worker-turn.log")
	want := "args=work turn --chat c1\noops\n"
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := os.ReadFile(log)
		if string(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q; want %q", log, got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartReportsAMissingBinary(t *testing.T) {
	t.Setenv("CROSSCHAT_WORKER_BIN", "/nonexistent/crosschat")
	err := Start(context.Background(), "finish")
	if want := "worker finish: start /nonexistent/crosschat: fork/exec /nonexistent/crosschat: no such file or directory"; err == nil || err.Error() != want {
		t.Fatalf("Start = %v; want %s", err, want)
	}
}

func TestStartTurnsStartsAJoinerWhereCrosschatWasNeverLoaded(t *testing.T) {
	ctx := context.Background()
	started := filepath.Join(t.TempDir(), "started")
	bin := filepath.Join(t.TempDir(), "crosschat")
	if err := testjail.WriteExecutable(bin, []byte("#!/bin/sh\necho \"$*\" >> '"+started+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSCHAT_WORKER_BIN", bin)
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	self := proc.Process{PID: os.Getpid(), Start: start}
	unfound := ""
	for _, row := range []struct {
		name  string
		ready func(*registry.Registry, registry.Chat) error
		want  bool
	}{
		{"never loaded", nil, true},
		{"loaded", func(r *registry.Registry, _ registry.Chat) error { return r.Load(ctx, "claude", self, self) }, false},
		{"a joiner at work", func(r *registry.Registry, c registry.Chat) error {
			_, err := r.ClaimRunner(ctx, c.ChatID, self.PID, self.Start)
			return err
		}, false},
		{"started, its process not found yet", func(r *registry.Registry, c registry.Chat) error {
			m, err := r.Mint(ctx, registry.Chat{Engine: "codex", Terminal: "tmux:/s:%1"})
			unfound = m.ChatID
			return err
		}, true},
		{"ended", func(r *registry.Registry, c registry.Chat) error {
			_, err := r.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: "s", Source: "exit"})
			return err
		}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer reg.Close()
			c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s", HostPID: self.PID, HostStart: self.Start})
			if err != nil {
				t.Fatal(err)
			}
			if row.ready != nil {
				if err := row.ready(reg, c); err != nil {
					t.Fatal(err)
				}
			}
			if unfound != "" {
				c.ChatID, unfound = unfound, ""
			}
			// the sentinel shows every start asked for before it was made
			if err := errors.Join(StartTurns(ctx, reg, c.ChatID), Start(ctx, "sentinel", c.ChatID)); err != nil {
				t.Fatal(err)
			}
			want := []string{"work sentinel " + c.ChatID}
			if row.want {
				want = append([]string{"work join --chat " + c.ChatID}, want...)
			}
			var got []string
			for deadline := time.Now().Add(5 * time.Second); len(got) < len(want) && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				raw, _ := os.ReadFile(started)
				got = nil
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.HasSuffix(line, c.ChatID) {
						got = append(got, line)
					}
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: started %q; want %q", started, got, want)
			}
		})
	}
}
