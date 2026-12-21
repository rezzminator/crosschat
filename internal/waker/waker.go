// Package waker delivers a host's pending mail through its engine's native
// route while the host runs, and keeps what the engine knows of its chats
// fresh in the registry.
//
//   - Run: the loop; Inject, the delivery it calls; Perform, the ops it runs.
//   - watch.go: Watch, the `crosschat watch` line protocol of a plugin-hosted engine.
package waker

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/envelope"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/worker"
)

// Inject hands text to one running chat; nil is the delivery.
type Inject func(ctx context.Context, c registry.Chat, text string) error

// Perform runs one op (interrupt, rename, stop, select, retune) inside the
// chat's own adapter process; nil is done.
type Perform func(ctx context.Context, c registry.Chat, kind, arg string) error

// PerformOf is eng's Performer, or a Perform that has no route.
func PerformOf(eng engine.Engine) Perform {
	if p, ok := eng.(engine.Performer); ok {
		return p.Perform
	}
	return func(_ context.Context, _ registry.Chat, kind, _ string) error {
		return &engine.ErrNoRoute{Engine: eng.Name(), What: "perform " + kind, Why: "no in-process route"}
	}
}

// Intervals of the loop; tests shorten them.
var (
	tick         = time.Second
	refreshEvery = 15 * time.Second
	// interruptWait is how long an interrupt row waits for the chat to go idle.
	interruptWait = 10 * time.Second
	interruptPoll = 500 * time.Millisecond
)

// Run first records the session a Resumer's host was started on, then
// delivers the mail and performs the ops of every running chat of eng on
// host through inject and perform, once a tick, and refreshes those chats
// through eng every refreshEvery, first at once. It returns nil when the
// host is gone, ctx's error when ctx ends.
func Run(ctx context.Context, reg *registry.Registry, eng engine.Engine, host proc.Process, inject Inject, perform Perform) error {
	if r, ok := eng.(engine.Resumer); ok {
		if session := r.Resumed(host); session != "" {
			e := registry.Event{Kind: registry.Start, Engine: eng.Name(), SessionID: session, Home: engine.Home(eng.Name()), Source: "resume", HostPID: host.PID, HostStart: host.Start}
			if _, err := reg.Record(ctx, e); err != nil {
				jsonlog.Error("waker", "record resumed session", "engine", eng.Name(), "session", session, "error", err.Error())
			}
		}
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var refreshed time.Time
	for {
		if !proc.Alive(host.PID, host.Start) {
			return nil
		}
		refresh := time.Since(refreshed) >= refreshEvery
		if refresh {
			refreshed = time.Now()
		}
		if err := Pass(ctx, reg, eng, host, inject, perform, refresh); err != nil && ctx.Err() == nil {
			jsonlog.Error("waker", "pass failed", "engine", eng.Name(), "host_pid", host.PID, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Pass is one tick of Run: fire due schedules (starting headless runners),
// Reap, perform the ops of the chats on host, then for each running pane
// chat on host an optional refresh (with the terminal this process runs in)
// and the delivery of its claimed mail. A headless chat's mail is its turn
// runner's.
func Pass(ctx context.Context, reg *registry.Registry, eng engine.Engine, host proc.Process, inject Inject, perform Perform, refresh bool) error {
	var errs error
	if fired, err := reg.FireDue(ctx, time.Now()); err != nil {
		errs = err
	} else if len(fired) > 0 {
		errs = worker.StartTurns(ctx, reg, fired...)
	}
	if err := reg.Reap(ctx); err != nil {
		return errors.Join(errs, err)
	}
	chats, err := reg.OnHost(ctx, eng.Name(), host.PID, host.Start)
	if err != nil {
		return errors.Join(errs, err)
	}
	errs = errors.Join(errs, performOps(ctx, reg, chats, perform))
	here := string(terminal.Here(os.Getenv))
	for _, c := range chats {
		if c.Hosting == registry.HostingHeadless {
			continue
		}
		if refresh {
			e, err := eng.Refresh(ctx, c)
			if err == nil && e.Kind == 0 && here != "" && here != c.Terminal {
				e = registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID}
			}
			if err == nil && e.Kind != 0 {
				if e.Terminal == "" {
					e.Terminal = here
				}
				c, err = reg.Record(ctx, e)
			}
			errs = errors.Join(errs, err)
			if !c.Running() {
				continue
			}
		}
		errs = errors.Join(errs, deliver(ctx, reg, eng, c, inject, perform))
	}
	return errs
}

// performOps claims and performs every op of chats, finishing each with its
// result.
func performOps(ctx context.Context, reg *registry.Registry, chats []registry.Chat, perform Perform) error {
	if len(chats) == 0 {
		return nil
	}
	byID := map[string]registry.Chat{}
	ids := make([]string, len(chats))
	for i, c := range chats {
		byID[c.ChatID], ids[i] = c, c.ChatID
	}
	ops, err := reg.ClaimOps(ctx, ids)
	var errs error = err
	for _, o := range ops {
		opErr := perform(ctx, byID[o.ChatID], o.Kind, o.Arg)
		if opErr != nil {
			jsonlog.Error("waker", "op failed", "chat", o.ChatID, "op", o.Kind, "error", opErr.Error())
		}
		errs = errors.Join(errs, reg.FinishOp(ctx, o.ID, opErr))
	}
	return errs
}

// interrupt stops c's running turn before an interrupt row is injected: the
// engine's in-process route (this is c's own adapter), else Escape through
// c's terminal; then up to interruptWait for idle. It returns why the turn
// was not interrupted, "" when it was or c was not busy.
func interrupt(ctx context.Context, reg *registry.Registry, eng engine.Engine, c registry.Chat, perform Perform) string {
	// The pass read c before the claim: a turn that began since then reads
	// idle there, so the row is read again before deciding there is no turn.
	if got, err := reg.Get(ctx, c.ChatID); err == nil {
		c = got
	}
	if c.State != registry.StateBusy {
		return ""
	}
	err := perform(ctx, c, "interrupt", "")
	if err != nil {
		// The in-process route's failure is kept even when Escape then works.
		jsonlog.Info("waker", "interrupt falls back to Escape", "engine", c.Engine, "chat", c.ChatID, "error", err.Error())
		backend, terr := terminal.For(terminal.Ref(c.Terminal))
		if terr == nil {
			terr = backend.Keys(ctx, terminal.Ref(c.Terminal), []string{"Escape"}, false, 0)
		}
		if terr != nil {
			return err.Error() + "; " + terr.Error()
		}
	}
	deadline := time.Now().Add(interruptWait)
	for time.Now().Before(deadline) {
		if e, err := eng.Refresh(ctx, c); err == nil && e.Kind != 0 {
			if got, err := reg.Record(ctx, e); err == nil {
				c = got
			}
		}
		// A plugin-hosted engine reports idle through its own event lines,
		// so the row is re-read for what they recorded.
		if got, err := reg.Get(ctx, c.ChatID); err == nil {
			c = got
		}
		if c.State != registry.StateBusy {
			return ""
		}
		select {
		case <-ctx.Done():
			return ctx.Err().Error()
		case <-time.After(interruptPoll):
		}
	}
	return "still busy " + interruptWait.String() + " after the interrupt"
}

// deliver claims c's mail for the wake path and injects it as one text,
// interrupting a running turn first when a row asks; success marks it
// delivered, failure releases it with the error's text.
func deliver(ctx context.Context, reg *registry.Registry, eng engine.Engine, c registry.Chat, inject Inject, perform Perform) error {
	msgs, err := reg.Claim(ctx, c.ChatID, registry.ByWake)
	if err != nil || len(msgs) == 0 {
		return err
	}
	caveat := ""
	for _, m := range msgs {
		if m.Interrupt {
			if why := interrupt(ctx, reg, eng, c, perform); why != "" {
				caveat = "not interrupted: " + why
			}
			break
		}
	}
	text, err := envelope.Messages(ctx, reg, msgs)
	if err == nil {
		err = inject(ctx, c, text)
	}
	if err != nil {
		reason := err.Error()
		for _, m := range msgs {
			err = errors.Join(err, reg.Release(ctx, m.ID, reason))
		}
		return err
	}
	ids := make([]int64, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	if err := reg.Delivered(ctx, ids...); err != nil {
		return err
	}
	if caveat == "" {
		return nil
	}
	for _, m := range msgs {
		if m.Interrupt {
			err = errors.Join(err, reg.Note(ctx, m.ID, caveat))
		}
	}
	return err
}
