package proc

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
)

// Signal sends sig to pid only while pid is the process that started at
// start: the one door every crosschat signal goes through, so a reused pid
// is never hit. ErrNoProcess when that process is gone.
func Signal(pid int, start string, sig syscall.Signal) error {
	if pid <= 0 || start == "" {
		return fmt.Errorf("signal %d: process %d has no recorded start time", int(sig), pid)
	}
	now, err := Start(pid)
	if err != nil {
		return fmt.Errorf("signal %d to process %d: %w", int(sig), pid, err)
	}
	if now != start {
		return fmt.Errorf("signal %d to process %d: %w (the pid now runs a later process)", int(sig), pid, ErrNoProcess)
	}
	if err := syscall.Kill(pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("signal %d to process %d: %w", int(sig), pid, ErrNoProcess)
		}
		return fmt.Errorf("signal %d to process %d: %w", int(sig), pid, err)
	}
	return nil
}

// WaitGone polls until the process pid started at start is gone or limit
// passes; it reports whether it is gone.
func WaitGone(ctx context.Context, pid int, start string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for Alive(pid, start) {
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}
