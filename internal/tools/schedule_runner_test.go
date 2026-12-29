package tools

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// A schedule for a chat with no waker fires on time through the runner that
// setting it starts; the runner leaves once no schedule is left, and a
// second runner leaves at once while the first holds the lock.
func TestScheduleRunnerFiresOnTimeAndLeavesWhenNoneIsLeft(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	state := t.TempDir()
	t.Setenv("CROSSCHAT_STATE", state)
	schedulePoll = 20 * time.Millisecond
	t.Cleanup(func() { schedulePoll = time.Second })

	started := filepath.Join(t.TempDir(), "started")
	wbin := filepath.Join(t.TempDir(), "worker")
	if err := testjail.WriteExecutable(wbin, []byte("#!/bin/sh\necho \"$*\" >> '"+started+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSCHAT_WORKER_BIN", wbin)
	if _, err := run(t, reg, nil, "schedule", `{"action":"set","in":"1s","prompt":"wake up","chat":"beta"}`); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); len(got) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _ = os.ReadFile(started)
	}
	expect(t, "schedule set starts the runner ("+started+")", string(got), "work schedule\n")

	// While another process holds the lock, a runner leaves and fires nothing.
	lock, err := os.OpenFile(filepath.Join(state, "schedule.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := WorkSchedule(ctx, reg); err != nil {
		t.Fatal(err)
	}
	all, err := reg.Schedules(ctx, false)
	expect(t, "schedules left by a runner that found the lock held", []any{len(all), err}, []any{1, error(nil)})
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	set := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := WorkSchedule(runCtx, reg); err != nil {
		t.Fatal(err)
	}
	if late := time.Since(set); late > 2*time.Second {
		t.Errorf("the runner returned %s after start; want within 2s of the 1s schedule", late)
	}
	msgs, err := reg.Claim(ctx, chats["beta"].ChatID, registry.ByHook)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "wake up" {
		t.Fatalf("beta's mail = %+v, %v; want one \"wake up\"", msgs, err)
	}
	all, err = reg.Schedules(ctx, false)
	expect(t, "schedules left after the runner", []any{len(all), err}, []any{0, error(nil)})
}
