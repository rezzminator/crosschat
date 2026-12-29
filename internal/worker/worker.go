// Package worker is the one place a detached crosschat process is born: a
// headless turn, a kill finisher, a reload, a joiner.
//
//   - Start, StartTurns: this file.
package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// StartTurns is the one step after any message insert (a send, a fired
// schedule): it starts a turn runner for each of chatIDs that is headless,
// holds mail and has no live runner, and a joiner for each that runs on a
// screen without crosschat loaded or in a process not known yet.
func StartTurns(ctx context.Context, reg *registry.Registry, chatIDs ...string) error {
	chats, err := reg.Runnable(ctx, chatIDs...)
	if err != nil {
		return err
	}
	var errs error
	for _, c := range chats {
		errs = errors.Join(errs, Start(ctx, "turn", "--chat", c.ChatID))
	}
	for _, id := range chatIDs {
		c, err := reg.Get(ctx, id)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		unjoined, err := reg.Unjoined(ctx, c)
		errs = errors.Join(errs, err)
		if (unjoined || c.Unfound()) && (c.RunnerPID == 0 || !proc.Alive(c.RunnerPID, c.RunnerStart)) {
			errs = errors.Join(errs, Start(ctx, "join", "--chat", id))
		}
	}
	return errs
}

// Start runs `{this binary} work {kind} {args}` detached: its own session,
// stdin /dev/null, stdout and stderr appended to worker-{kind}.log in the log
// directory. CROSSCHAT_WORKER_BIN names another binary (tests set it).
func Start(ctx context.Context, kind string, args ...string) error {
	bin := os.Getenv("CROSSCHAT_WORKER_BIN")
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("worker %s: find this binary: %w", kind, err)
		}
		bin = self
	}
	dir, err := paths.LogDir()
	if err != nil {
		return fmt.Errorf("worker %s: %w", kind, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("worker %s: log directory: %w", kind, err)
	}
	log, err := os.OpenFile(filepath.Join(dir, "worker-"+kind+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("worker %s: %w", kind, err)
	}
	defer log.Close()
	// Not CommandContext: the worker outlives this process and its context.
	cmd := exec.Command(bin, append([]string{"work", kind}, args...)...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// A cancelled caller starts nothing; once started, the worker runs, and that is no failure.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("worker %s: %w", kind, err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("worker %s: start %s: %w", kind, bin, err)
	}
	// Reap it in the background so a long-lived parent leaves no zombie.
	go func() { _ = cmd.Wait() }()
	return nil
}
