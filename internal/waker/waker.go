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
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/adopt"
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

// Run first records the session a Resumer's host was started on, or the chat
// of a Starter's host that waits for its first prompt, then delivers the mail and performs the ops of every running chat of eng on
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
	self, err := own()
	if err == nil {
		err = reg.Load(ctx, eng.Name(), host, self)
	}
	if err != nil {
		jsonlog.Error("waker", "adapter not recorded: the chat reads as not joined", "engine", eng.Name(), "host_pid", host.PID, "error", err.Error())
	}
	// A process whose engine names no session yet is tied to its chat here: no hook does it before the first prompt.
	if _, ok := eng.(engine.Starter); ok {
		if err := adopt.Host(ctx, reg, host); err != nil && !errors.Is(err, engine.ErrNoSession) {
			jsonlog.Error("waker", "chat of the process not read", "engine", eng.Name(), "host_pid", host.PID, "error", err.Error())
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

// own is this process.
func own() (proc.Process, error) {
	pid := os.Getpid()
	start, err := proc.Start(pid)
	return proc.Process{PID: pid, Start: start}, err
}

// Pass is one tick of Run: fire due schedules (starting headless runners),
// ReapHosts, perform the ops of the chats on host, then for each running pane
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
	if err := reg.ReapHosts(ctx); err != nil {
		return errors.Join(errs, err)
	}
	shared := false
	if s, ok := eng.(engine.ServerSharer); ok {
		shared = s.SharedServer(host)
	}
	chats, err := served(ctx, reg, eng, host, shared)
	errs = errors.Join(errs, err) // the chats that could be read are still served
	errs = errors.Join(errs, performOps(ctx, reg, chats, perform))
	here := ""
	if refresh && len(chats) > 0 && !shared { // a shared server runs in no chat's pane
		ref, err := terminal.Here(ctx, os.Getenv)
		here, errs = string(ref), errors.Join(errs, err)
	}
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
		errs = errors.Join(errs, Deliver(ctx, reg, eng, c, inject, Command(eng), perform))
	}
	return errs
}

// served is the running chats whose mail this process, a waker on host,
// delivers: those of host, or for a server chats share, every chat of its
// home whose own process has no other adapter. It records itself as theirs,
// so they read as joined.
func served(ctx context.Context, reg *registry.Registry, eng engine.Engine, host proc.Process, shared bool) ([]registry.Chat, error) {
	if !shared {
		return reg.OnHost(ctx, eng.Name(), host.PID, host.Start)
	}
	self, err := own()
	if err != nil {
		return nil, err
	}
	running, err := reg.Running(ctx)
	if err != nil {
		return nil, err
	}
	var out []registry.Chat
	var errs error
	for _, c := range running {
		if c.Engine != eng.Name() || c.Home != engine.Home(eng.Name()) || c.Hosting != registry.HostingPane || c.Pending() {
			continue
		}
		if c.HostPID != 0 { // zero: no scan has found its screen yet
			screen := proc.Process{PID: c.HostPID, Start: c.HostStart}
			a, err := reg.Adapter(ctx, c.Engine, screen)
			if err == nil && a.PID == 0 {
				err = reg.Load(ctx, c.Engine, screen, self)
			}
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			if a.PID != 0 && a.PID != self.PID {
				continue
			}
		}
		out = append(out, c)
	}
	return out, errs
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
		backend, terr := registry.TerminalFor(terminal.Ref(c.Terminal), proc.Process{PID: c.HostPID, Start: c.HostStart})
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

// Command types an engine's own command into a chat's input, as a person
// would: no engine takes one through its message route.
func Command(eng engine.Engine) Inject {
	return func(ctx context.Context, c registry.Chat, command string) error {
		return typeCommand(ctx, eng, c, command)
	}
}

func typeCommand(ctx context.Context, eng engine.Engine, c registry.Chat, command string) error {
	if s, ok := eng.(engine.Starter); ok {
		if unstarted, err := s.Unstarted(c); err != nil {
			return err
		} else if unstarted {
			return s.FirstPrompt(ctx, c, command)
		}
	}
	ref := terminal.Ref(c.Terminal)
	backend, err := registry.TerminalFor(ref, proc.Process{PID: c.HostPID, Start: c.HostStart})
	if err != nil {
		return fmt.Errorf("a command is typed into the chat's own terminal: %w", err)
	}
	return engine.TypeInput(ctx, eng, backend, ref, command)
}

// Deliver claims c's mail for the wake path and injects it as one text,
// interrupting a running turn first when a row asks; success marks it
// delivered, failure releases it with the error's text. An unconfirmed
// injection may have landed, so it counts as delivered, the doubt noted.
// command types an engine's own command, which no inject takes.
func Deliver(ctx context.Context, reg *registry.Registry, eng engine.Engine, c registry.Chat, inject, command Inject, perform Perform) error {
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
	// c was read before the claim: an interrupt, or a first prompt, changes it.
	if got, gerr := reg.Get(ctx, c.ChatID); gerr == nil {
		c = got
	}
	text, err := envelope.Messages(ctx, reg, msgs)
	sent := time.Now()
	switch {
	case err != nil:
	case registry.IsCommand(msgs[0].Body): // Claim gives a command alone
		err = command(ctx, c, text)
	default:
		err = inject(ctx, c, text)
	}
	if errors.Is(err, engine.ErrInputHeld) {
		held, reason := err, err.Error()
		err = nil
		for _, m := range msgs {
			err = errors.Join(err, reg.Defer(ctx, m.ID, m.ClaimedAt, reason))
		}
		if first := new(engine.FirstPromptHeld); errors.As(held, &first) { // the mail behind these waits for the same
			err = errors.Join(err, reg.NotePending(ctx, c.ChatID, reason))
		}
		return err
	}
	doubt := ""
	if errors.Is(err, terminal.ErrUnconfirmed) {
		jsonlog.Error("waker", "delivery unconfirmed", "chat", c.ChatID, "error", err.Error())
		doubt, err = err.Error(), nil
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
	// An idle chat can answer before the injection returns, and a wait looks
	// for an answer later than the delivery: its mail counts from the send. A
	// busy one's counts from now, past the answer of the turn it was in.
	if c.State != registry.StateIdle {
		sent = time.Now()
	}
	if err := reg.DeliveredAt(ctx, sent, ids...); err != nil {
		return err
	}
	for _, m := range msgs {
		note := doubt
		if m.Interrupt && caveat != "" {
			note = strings.TrimSuffix(caveat+"; "+doubt, "; ")
		}
		if note != "" {
			err = errors.Join(err, reg.Note(ctx, m.ID, note))
		}
	}
	return err
}
