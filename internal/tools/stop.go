package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// Waits of the stop door: the finisher's clean stop and end's hard one.
const (
	killGrace = 10 * time.Second
	endGrace  = 5 * time.Second
)

// stopData is the structured result of kill, unkill, end and exit.
type stopData struct {
	Address string `json:"address"`
	ChatID  string `json:"chat_id"`
	Outcome string `json:"outcome"` // pending | stopped | hidden | cleared | restored | none
}

// kill is `kill`: a pending kill the finisher carries out when the chat's
// turn ends (at once with now); a headless chat with no turn running ends
// here, and one that had ended is only hidden from ls.
func kill(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat string `json:"chat"`
		Now  bool   `json:"now"`
	}
	if err := decode("kill", args, &a); err != nil {
		return Result{}, err
	}
	if a.Chat == "" {
		return Result{}, errors.New("kill: chat is required")
	}
	c, err := chatOrCaller(ctx, reg, "kill", a.Chat, nil)
	if err != nil {
		return Result{}, err
	}
	return requestKill(ctx, reg, c, a.Now)
}

// exitChat is `exit`: kill of the caller, acting when its turn ends.
func exitChat(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	if err := decode("exit", args, &struct{}{}); err != nil {
		return Result{}, err
	}
	c, err := chatOrCaller(ctx, reg, "exit", "", caller)
	if err != nil {
		return Result{}, err
	}
	return requestKill(ctx, reg, c, false)
}

func requestKill(ctx context.Context, reg *registry.Registry, c registry.Chat, now bool) (Result, error) {
	c, err := begun(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	if !c.Running() {
		at := time.Now().UnixMilli()
		hidden, err := reg.Set(ctx, c.ChatID, registry.Patch{KilledAt: &at})
		if err != nil {
			return Result{}, err
		}
		if !hidden.Running() {
			return stopResult(ctx, reg, hidden, "hidden", "%q (%s) had ended; ls lists it no more, unkill brings it back")
		}
		// Opened since the look above: it is killed as a running chat.
		shown := int64(0)
		if c, err = reg.Set(ctx, c.ChatID, registry.Patch{KilledAt: &shown}); err != nil {
			return Result{}, err
		}
	}
	if c.Hosting == registry.HostingHeadless && !runnerLive(c) {
		c, err := stopChat(ctx, reg, c, "killed", killGrace)
		if err != nil {
			return Result{}, err
		}
		return stopResult(ctx, reg, c, "stopped", "killed %q (%s): it had no turn running")
	}
	at := time.Now().UnixMilli()
	if c, err = reg.Set(ctx, c.ChatID, registry.Patch{KillAt: &at}); err != nil {
		return Result{}, err
	}
	w := []string{"--chat", c.ChatID}
	if now {
		w = append(w, "--now")
	}
	if err := startWorker(ctx, "finish", w...); err != nil {
		return Result{}, err
	}
	if now {
		return stopResult(ctx, reg, c, "pending", "killing %q (%s) now")
	}
	return stopResult(ctx, reg, c, "pending", "kill pending: %q (%s) stops when its turn ends; unkill cancels it")
}

// unkill is `unkill`: clears a pending kill, or lists a killed chat again.
func unkill(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	c, err := chatArgument(ctx, reg, "unkill", args)
	if err != nil {
		return Result{}, err
	}
	claimed, ok, err := reg.ClaimKill(ctx, c.ChatID)
	if err != nil {
		return Result{}, err
	}
	if !ok && c.KilledAt != 0 {
		shown := int64(0)
		if c, err = reg.Set(ctx, c.ChatID, registry.Patch{KilledAt: &shown}); err != nil {
			return Result{}, err
		}
		return stopResult(ctx, reg, c, "restored", "%q (%s) is listed again; open resumes it")
	}
	if !ok {
		return stopResult(ctx, reg, c, "none", "%q (%s) had no pending kill")
	}
	return stopResult(ctx, reg, claimed, "cleared", "cleared the pending kill of %q (%s)")
}

// end is `end`: stops the chat now, SIGTERM then SIGKILL, no clean stop.
func end(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	c, err := chatArgument(ctx, reg, "end", args)
	if err != nil {
		return Result{}, err
	}
	if c, err = begun(ctx, reg, c); err != nil {
		return Result{}, err
	}
	if !c.Running() && c.Pending() && c.EndReason == "lost" { // finding it, just now or at an earlier look, ended it
		return stopResult(ctx, reg, c, "stopped", "ended %q (%s): its terminal went before it began a session")
	}
	if !c.Running() {
		return Result{}, fmt.Errorf("end: chat %s: %w", c.ChatID, ErrNotRunning)
	}
	if c, err = stopChat(ctx, reg, c, "ended", endGrace); err != nil {
		return Result{}, err
	}
	return stopResult(ctx, reg, c, "stopped", "ended %q (%s)")
}

func stopResult(ctx context.Context, reg *registry.Registry, c registry.Chat, outcome, format string) (Result, error) {
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: fmt.Sprintf(format, addr, c.ChatID), Data: stopData{Address: addr, ChatID: c.ChatID, Outcome: outcome}}, nil
}

// stopChat is the one door that stops a chat's process: reason "killed"
// asks the engine's Stopper first; otherwise, and when that leaves the
// process up past grace, SIGTERM then SIGKILL, each behind the pid and
// start-time check; a chat sharing its process with another running chat is
// only recorded ended. It closes a terminal crosschat spawned and records End.
func stopChat(ctx context.Context, reg *registry.Registry, c registry.Chat, reason string, grace time.Duration) (registry.Chat, error) {
	pid, start := c.HostPID, c.HostStart
	if c.Hosting == registry.HostingHeadless {
		pid, start = c.RunnerPID, c.RunnerStart // the turn runner takes its engine process down with it
	}
	// A process hosting other running chats is left up, and so is its terminal.
	shared := false
	if eng, err := engine.For(c.Engine); err == nil && c.Hosting != registry.HostingHeadless {
		if h, ok := eng.(engine.HostSharer); ok {
			if shared, err = h.SharedHost(ctx, reg, c); err != nil {
				return c, fmt.Errorf("stop chat %s: %w", c.ChatID, err)
			}
		}
	}
	if shared {
		return reg.Record(ctx, registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: reason})
	}
	// The pane is proven to be the chat's while its process still runs to prove
	// it by; a pane that cannot be proven is left open.
	// shortcut: Origin "created" stands for "crosschat spawned its terminal";
	// an outside chat crosschat later opened in a window keeps that window.
	ours := false
	var unproven error
	if c.Origin == "created" && c.Hosting == registry.HostingPane && c.Terminal != "" {
		b, ref, err := paneOf(c)
		if err == nil {
			ours, err = b.Alive(ctx, ref)
		}
		if err != nil {
			ours, unproven = false, err
			jsonlog.Error("tools", "terminal left open: cannot tell whether it holds the chat", "chat", c.ChatID, "terminal", c.Terminal, "error", err.Error())
		}
	}
	if pid != 0 && proc.Alive(pid, start) {
		stopped := false
		if reason == "killed" && c.Hosting != registry.HostingHeadless {
			if eng, err := engine.For(c.Engine); err == nil {
				if s, ok := eng.(engine.Stopper); ok {
					if err := s.Stop(ctx, c); err != nil && !errors.Is(err, proc.ErrNoProcess) {
						return c, fmt.Errorf("stop chat %s: %w", c.ChatID, err)
					}
					stopped = true
				}
			}
		}
		if !stopped {
			if err := proc.Signal(pid, start, syscall.SIGTERM); err != nil && !errors.Is(err, proc.ErrNoProcess) {
				return c, fmt.Errorf("stop chat %s: %w", c.ChatID, err)
			}
		}
		if !proc.WaitGone(ctx, pid, start, grace) {
			if err := proc.Signal(pid, start, syscall.SIGKILL); err != nil && !errors.Is(err, proc.ErrNoProcess) {
				return c, fmt.Errorf("stop chat %s: %w", c.ChatID, err)
			}
			proc.WaitGone(ctx, pid, start, grace)
		}
	}
	if ours {
		if err := closePane(ctx, terminal.Ref(c.Terminal)); err != nil {
			return c, fmt.Errorf("stop chat %s: close its terminal: %w", c.ChatID, err)
		}
	}
	if unproven != nil {
		// Recorded as ended, not killed: ls keeps listing the chat whose terminal stays open.
		ended, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: "ended"})
		if err != nil {
			return c, errors.Join(unproven, err)
		}
		return ended, fmt.Errorf("stopped chat %s, but its terminal %s could not be checked and is left open: %w", c.ChatID, c.Terminal, unproven)
	}
	return reg.Record(ctx, registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: reason})
}

// closePane closes the pane a stopped chat ran in, when it outlived the process.
func closePane(ctx context.Context, ref terminal.Ref) error {
	b, err := registry.TerminalFor(ref, proc.Process{})
	if err != nil {
		return err
	}
	alive, err := b.Alive(ctx, ref)
	if err != nil || !alive {
		return err
	}
	closeErr := b.Close(ctx, ref)
	if closeErr == nil {
		return nil
	}
	// its process just exited: the pane can go by itself between the look and the close
	if alive, err = b.Alive(ctx, ref); alive || err != nil {
		return errors.Join(closeErr, err)
	}
	return nil
}
