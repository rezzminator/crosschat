package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/worker"
)

// schedulePoll bounds the runner's sleep, so a schedule set while it sleeps
// toward a later one still fires on time.
var schedulePoll = time.Second

// scheduleLock is the file whose exclusive lock makes one schedule runner
// per state directory.
func scheduleLock() (*os.File, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("schedule runner: state directory: %w", err)
	}
	return os.OpenFile(filepath.Join(dir, "schedule.lock"), os.O_CREATE|os.O_RDWR, 0o600)
}

// tryLock takes f's lock without waiting; false when another process holds it.
func tryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// ensureScheduleRunner starts `work schedule` when schedules wait and no
// runner holds the lock: a chat with no waker (headless, ended) gets its
// schedule on time only through the runner.
func ensureScheduleRunner(ctx context.Context, reg *registry.Registry) error {
	all, err := reg.Schedules(ctx, false)
	if err != nil || len(all) == 0 {
		return err
	}
	f, err := scheduleLock()
	if err != nil {
		return err
	}
	defer f.Close()
	free, err := tryLock(f)
	if err != nil || !free {
		return err
	}
	// Released at once: the runner takes it; a race between two starters
	// leaves one runner, the other exits on the held lock.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return worker.Start(ctx, "schedule")
}

// WorkSchedule is `work schedule`: while any schedule exists it fires the
// due ones and starts their headless turns, sleeping toward the next; it
// exits when none is left. A second runner exits at once.
func WorkSchedule(ctx context.Context, reg *registry.Registry) error {
	f, err := scheduleLock()
	if err != nil {
		return fmt.Errorf("work schedule: %w", err)
	}
	defer f.Close()
	if held, err := tryLock(f); err != nil || !held {
		return err
	}
	for {
		if err := FireDue(ctx, reg); err != nil {
			return fmt.Errorf("work schedule: %w", err)
		}
		all, err := reg.Schedules(ctx, false)
		if err != nil {
			return fmt.Errorf("work schedule: %w", err)
		}
		if len(all) == 0 {
			// A schedule set after that read found the lock still held and
			// started no runner: look once more after letting go.
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
				return fmt.Errorf("work schedule: unlock: %w", err)
			}
			if all, err = reg.Schedules(ctx, false); err != nil || len(all) == 0 {
				return err
			}
			if held, err := tryLock(f); err != nil || !held {
				return err
			}
			jsonlog.Info("schedule", "runner kept going for a schedule set as it was leaving")
			continue
		}
		wait := min(time.Until(time.UnixMilli(all[0].NextAt)), schedulePoll)
		if err := sleep(ctx, max(wait, 0)); err != nil {
			return err
		}
	}
}
