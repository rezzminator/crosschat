package tools

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/envelope"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/waker"
	"github.com/rezzminator/crosschat/internal/worker"
)

// Limits of the workers: one headless turn, the finisher's wait for the
// turn to end, the reload worker's.
const (
	turnLimit  = 2 * time.Hour
	workerPoll = 2 * time.Second
	signalPoll = 500 * time.Millisecond
)

// finishLimit bounds the finisher's and the joiner's wait; tests shorten it.
var finishLimit = 24 * time.Hour

// reloadLimit bounds the reload worker's wait for an idle chat; tests shorten it.
var reloadLimit = time.Hour

// WorkTurn is `work turn`: this process takes the chat's runner slot and
// runs one engine turn per batch of mail until none is left; a second
// runner for the same chat exits at once.
func WorkTurn(ctx context.Context, reg *registry.Registry, chatID string) error {
	pid := os.Getpid()
	start, err := proc.Start(pid)
	if err != nil {
		return fmt.Errorf("work turn: %w", err)
	}
	for {
		won, err := reg.ClaimRunner(ctx, chatID, pid, start)
		if err != nil || !won {
			return err
		}
		err = turns(ctx, reg, chatID)
		if rerr := reg.ReleaseRunner(context.WithoutCancel(ctx), chatID, pid); rerr != nil {
			return errors.Join(err, rerr)
		}
		if err != nil {
			return err
		}
		// Mail posted between the last claim and the release found the
		// slot held and started no runner: take it here.
		more, err := reg.Runnable(ctx, chatID)
		if err != nil || len(more) == 0 {
			return err
		}
	}
}

// turns runs a turn for each batch of claimed mail.
func turns(ctx context.Context, reg *registry.Registry, chatID string) error {
	for {
		c, err := reg.Get(ctx, chatID)
		if err != nil {
			return err
		}
		closed := !c.Running()
		if closed {
			// A closed chat runs only for mail that asked to wake it.
			due, err := reg.WakeDue(ctx, chatID)
			if err != nil || len(due) == 0 {
				return err
			}
		}
		msgs, err := reg.Claim(ctx, chatID, registry.ByWake)
		if err != nil || len(msgs) == 0 {
			return err
		}
		turnErr := turn(ctx, reg, c, msgs)
		if closed {
			// The turn's records revived the chat: it was closed, and stays so, a failed turn's too.
			if c, err = reg.Get(context.WithoutCancel(ctx), chatID); err != nil {
				return errors.Join(turnErr, err)
			}
			if _, err := reg.Record(context.WithoutCancel(ctx), registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: "ended"}); err != nil {
				return errors.Join(turnErr, err)
			}
		}
		if turnErr != nil {
			return turnErr
		}
	}
}

// turn runs one headless engine turn over msgs and records what its hooks
// did not: the session it bound, the prompt, the answer or the error.
func turn(ctx context.Context, reg *registry.Registry, c registry.Chat, msgs []registry.Message) error {
	ids := make([]int64, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	release := func(why error) error {
		var errs error
		for _, m := range msgs {
			errs = errors.Join(errs, reg.Release(context.WithoutCancel(ctx), m.ID, m.ClaimedAt, why.Error()))
		}
		_, rerr := reg.Record(context.WithoutCancel(ctx), registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID, Error: why.Error()})
		return errors.Join(why, errs, rerr)
	}
	_, launcher, err := launcherOf(c.Engine)
	if err != nil {
		return release(err)
	}
	spec, err := launch.Decode(c.Launch)
	if err != nil {
		return release(err)
	}
	text, err := envelope.Messages(ctx, reg, msgs, engine.CallCommand(c.Engine, spec.Env))
	if err != nil {
		return release(err)
	}
	var tc terminal.Command
	if c.Pending() && c.ParentChat != "" {
		parent, perr := reg.Get(ctx, c.ParentChat)
		if perr != nil {
			return release(perr)
		}
		tc, err = launcher.Fork(parent, c, spec, true, text)
	} else {
		tc, err = launcher.Turn(c, spec, text)
	}
	if err != nil {
		return release(err)
	}
	tc = prepare(tc, c, spec)
	tctx, cancel := context.WithTimeout(ctx, turnLimit)
	defer cancel()
	cmd := exec.CommandContext(tctx, tc.Argv[0], tc.Argv[1:]...)
	cmd.Dir = tc.Dir
	cmd.Env = os.Environ()
	for k, v := range tc.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = killGrace
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	began := time.Now()
	if err := cmd.Start(); err != nil {
		return release(fmt.Errorf("start the turn of chat %s: %w", c.ChatID, err))
	}
	if err := reg.Delivered(ctx, ids...); err != nil {
		return errors.Join(err, cmd.Process.Kill())
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID, State: registry.StateBusy}); err != nil {
		return errors.Join(err, cmd.Process.Kill())
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	runErr := waitTurn(ctx, reg, c.ChatID, cmd.Process, done)
	return finishTurn(context.WithoutCancel(ctx), reg, c.ChatID, launcher.TurnResult, stdout.Bytes(), stderr.String(), runErr, text, began)
}

// waitTurn waits for the turn's process, sending it SIGINT once when an
// interrupt row reaches the chat.
func waitTurn(ctx context.Context, reg *registry.Registry, chatID string, p *os.Process, done <-chan error) error {
	t := time.NewTicker(signalPoll)
	defer t.Stop()
	interrupted := false
	for {
		select {
		case err := <-done:
			return err
		case <-t.C:
			if interrupted {
				continue
			}
			if has, err := reg.HasInterrupt(ctx, chatID); err == nil && has {
				interrupted = true
				_ = p.Signal(syscall.SIGINT) // a process already gone has nothing to interrupt
			}
		}
	}
}

// finishTurn records a finished turn: binds a pending chat to the session
// the turn made (rule 8), then the prompt and answer its hooks left
// unrecorded, or the turn's error.
func finishTurn(ctx context.Context, reg *registry.Registry, chatID string, result func([]byte) (string, string, string, error), stdout []byte, stderr string, runErr error, text string, began time.Time) error {
	sessionID, answer, turnErr, perr := result(stdout)
	c, err := reg.Get(ctx, chatID)
	if err != nil {
		return err
	}
	if c.Pending() && sessionID != "" {
		if c, err = reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: c.Engine, SessionID: sessionID, ChatID: c.ChatID, Source: "startup", Directory: c.Directory}); err != nil {
			return err
		}
	}
	if turnErr == "" && perr != nil {
		turnErr = perr.Error()
		if runErr != nil {
			turnErr = fmt.Sprintf("%v: %s", runErr, lastLine(stderr))
		}
	}
	if turnErr != "" {
		_, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID, Error: turnErr})
		return err
	}
	if c.LastPromptAt < began.UnixMilli() {
		if c, err = reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: c.Engine, SessionID: c.SessionID, Prompt: text, At: began}); err != nil {
			return err
		}
	}
	if c.LastAnswerAt < began.UnixMilli() {
		_, err = reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: c.Engine, SessionID: c.SessionID, Answer: answer})
		return err
	}
	if c.State == registry.StateBusy {
		_, err = reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID, State: registry.StateIdle})
	}
	return err
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// WorkFinish is `work finish`: waits for the chat's turn to end (not with
// now), claims the pending kill (an unkill in between wins) and stops it.
func WorkFinish(ctx context.Context, reg *registry.Registry, chatID string, now bool) error {
	c, err := waitIdle(ctx, reg, chatID, workerPoll, finishLimit, func(c registry.Chat) bool {
		return !c.Running() || c.KillAt == 0 || now || (c.State == registry.StateIdle && !runnerLive(c))
	})
	if err != nil {
		return err
	}
	if !c.Running() {
		_, _, err := reg.ClaimKill(ctx, chatID)
		return err
	}
	c, ok, err := reg.ClaimKill(ctx, chatID)
	if err != nil || !ok {
		return err
	}
	_, err = stopChat(ctx, reg, c, "killed", killGrace)
	return err
}

// liveReload is the chat's pending order. One whose worker is gone is dropped,
// with the chat minted for it, so that nothing restarts the chat for it later.
func liveReload(ctx context.Context, reg *registry.Registry, chatID string) (registry.ReloadOrder, bool, error) {
	o, ok, err := reg.PendingReload(ctx, chatID)
	if err != nil || !ok || o.Half { // a half done --new waits for nothing and is no worker's
		return registry.ReloadOrder{}, false, err
	}
	if o.Live(time.Now()) {
		return o, true, nil
	}
	stale, claimed, err := reg.ClaimReload(ctx, chatID, o.At)
	if err != nil {
		return registry.ReloadOrder{}, false, err
	}
	if claimed {
		jsonlog.Info("reload", "dropped the order of a worker that is gone", "chat", chatID, "successor", stale.New,
			"outcome", "skipped", "cause", "worker-gone")
		if stale.New != "" && !stale.Taken {
			dropReplaced(ctx, reg, stale.New)
		}
	}
	return registry.ReloadOrder{}, false, nil
}

// dropReplaced drops the chat minted for an order that no longer stands; what
// fails is logged and returned as a sentence for the caller, the reload going on.
func dropReplaced(ctx context.Context, reg *registry.Registry, chatID string) string {
	if err := dropTarget(context.WithoutCancel(ctx), reg, chatID); err != nil {
		jsonlog.Error("reload", "cannot end the chat minted for a replaced reload", "chat", chatID, "error", err.Error())
		return fmt.Sprintf("; chat %s, minted for the replaced reload, could not be ended: %v", chatID, err)
	}
	return ""
}

// AdoptReload makes the order of a worker started by an older binary, which
// wrote what it asks for on the chat's row and passed the rest as flags. A
// worker with no flags takes the order already waiting.
func AdoptReload(ctx context.Context, reg *registry.Registry, chatID string, o registry.ReloadOrder) error {
	_, waits, err := liveReload(ctx, reg, chatID)
	if err != nil || waits && !o.Force && !o.Hide && o.New == "" && len(o.Then) == 0 {
		return err
	}
	o.At = time.Now().UnixMilli()
	previous, err := reg.SetReload(ctx, chatID, o)
	if err != nil {
		return err
	}
	if previous != nil && previous.New != "" && previous.New != o.New && !previous.Taken {
		dropReplaced(ctx, reg, previous.New)
	}
	return nil
}

// restart is a pane restart made ready: all that can fail before the old
// process is touched.
type restart struct {
	c, target registry.Chat // the chat, and the one the new process runs as
	b         terminal.Backend
	ref       terminal.Ref
	cmd       terminal.Command
	prompted  bool // cmd gives the first then text as its prompt
}

func planRestart(ctx context.Context, reg *registry.Registry, chatID string, order registry.ReloadOrder) (restart, error) {
	c, err := reg.Get(ctx, chatID)
	if err != nil {
		return restart{}, err
	}
	if !c.Running() {
		return restart{}, fmt.Errorf("reload chat %s: %w", chatID, ErrNotRunning)
	}
	p := restart{c: c, target: c}
	if p.b, p.ref, err = paneOf(c); err != nil {
		return p, err
	}
	if order.New == "" { // in memory alone until the pane restarted
		p.target.Launch = cmp.Or(order.Launch, c.Launch)
		p.target.Model, p.target.Effort = cmp.Or(order.Model, c.Model), cmp.Or(order.Effort, c.Effort)
		p.target.Directory, p.target.Home = cmp.Or(order.Directory, c.Directory), cmp.Or(order.Home, c.Home)
	} else {
		if p.target, err = reg.Get(ctx, order.New); err != nil {
			return p, err
		}
		if keepsName(c) {
			p.target.Name = c.Name
		}
	}
	_, launcher, err := launcherOf(p.target.Engine)
	if err != nil {
		return p, err
	}
	spec, err := launch.Decode(p.target.Launch)
	if err != nil {
		return p, err
	}
	// The then text is the restarted process's first prompt, so its turn starts
	// at once, waiting for no adapter to load. An engine that cannot resume with a prompt gets it as mail.
	prompt := ""
	if len(order.Then) > 0 {
		prompt = order.Then[0]
	}
	tc, err := launcher.Interactive(p.target, spec, prompt)
	var noRoute *engine.ErrNoRoute
	if errors.As(err, &noRoute) && prompt != "" {
		prompt = ""
		tc, err = launcher.Interactive(p.target, spec, "")
	}
	if err != nil {
		return p, err
	}
	p.cmd, p.prompted = prepare(tc, p.target, spec), prompt != ""
	return p, nil
}

// WorkReload is `work reload`: it waits for the pane chat's turn to end (not
// when forced), asking the engine at each look and once more when the restart
// is ready, then takes the chat's pending order and restarts the pane resuming
// its session or, for a new chat, as the one minted for it (the old one ends
// replaced, hidden with hide). The row takes the order's launch and home only
// once the pane restarted. The first then text is the restarted process's first
// prompt, the others follow it turn by turn. A worker whose order another one
// took does nothing.
func WorkReload(ctx context.Context, reg *registry.Registry, chatID string) (err error) {
	began := time.Now()
	var order registry.ReloadOrder
	claimed, restarted, cause := false, false, "error"
	owed := false // the record is not made good: the restart stays for the next look
	defer func() {
		outcome := "done"
		switch {
		case err != nil:
			outcome = "failed"
			if claimed && !restarted && order.New != "" {
				err = errors.Join(err, dropTarget(context.WithoutCancel(ctx), reg, order.New))
			}
		case !restarted:
			outcome = "skipped"
		}
		if claimed && !restarted && !owed { // the order is spent; a newer one stays
			_, _, derr := reg.ClaimReload(context.WithoutCancel(ctx), chatID, order.At)
			_, eerr := reg.EndRestart(context.WithoutCancel(ctx), chatID, order.At)
			err = errors.Join(err, derr, eerr)
		}
		jsonlog.Info("reload", "reload worker", "chat", chatID, "successor", order.New, "outcome", outcome, "cause", cause,
			"ms", time.Since(began).Milliseconds())
	}()
	ready, pending, refused := false, false, ""
	var lookErr error
	pid := os.Getpid()
	start, err := proc.Start(pid)
	if err != nil {
		return fmt.Errorf("work reload: %w", err)
	}
	idle := func(c registry.Chat) bool {
		eng, _, err := launcherOf(c.Engine)
		if err == nil {
			c, err = waker.Refresh(ctx, reg, eng, c)
		}
		if err != nil && err.Error() != refused {
			refused = err.Error()
			jsonlog.Error("reload", "cannot tell whether the chat's turn ended", "chat", chatID, "error", refused)
		}
		return c.State == registry.StateIdle
	}
	var plan restart
	var planErr error
	for {
		_, err = waitIdle(ctx, reg, chatID, workerPoll, time.Until(began.Add(reloadLimit)), func(c registry.Chat) bool {
			ready = true
			order, pending, lookErr = reg.PendingReload(ctx, chatID)
			if lookErr != nil || !pending || order.Taken {
				return true
			}
			if order.WorkerPID != pid && (order.WorkerPID == 0 || !proc.Alive(order.WorkerPID, order.WorkerStart)) {
				if _, _, lookErr = reg.HoldReload(ctx, chatID, order.At, pid, start, nil); lookErr != nil {
					return true
				}
			}
			// Another worker's restart is in flight: the pane's old process is gone, the new one not
			// recorded. One whose worker died is made good here.
			if order.Behind != nil || c.Hosting == registry.HostingPane && c.Running() && c.Terminal == "" && c.HostPID == 0 {
				healRestarts(ctx, reg)
				ready = false
				return false
			}
			ready = order.Force || !c.Running() || idle(c)
			return ready
		})
		if err = errors.Join(err, lookErr); err != nil {
			return err
		}
		if !pending || order.Taken {
			cause = "superseded"
			return nil
		}
		if ready {
			if plan, planErr = planRestart(ctx, reg, chatID, order); planErr != nil || order.Force {
				break
			}
			// A turn may have started since the look: the last one is right before the restart.
			var now registry.Chat
			if now, planErr = reg.Get(ctx, chatID); planErr != nil || idle(now) {
				break
			}
			if time.Since(began) < reloadLimit {
				continue
			}
		}
		// A busy chat is never restarted; an order asked since is its own worker's.
		if time.Since(time.UnixMilli(order.At)) < reloadLimit {
			cause = "superseded"
			return nil
		}
		cause = "busy-too-long"
		if order, claimed, err = reg.ClaimReload(ctx, chatID, order.At); err != nil || !claimed {
			return err
		}
		return fmt.Errorf("reload chat %s: still busy after %s, not restarted", chatID, reloadLimit)
	}
	old := registry.OldPane{Terminal: string(plan.ref), PID: plan.c.HostPID, Start: plan.c.HostStart, Prompted: plan.prompted}
	if order, claimed, err = reg.HoldReload(ctx, chatID, order.At, pid, start, &old); err != nil {
		return err
	}
	if !claimed {
		cause = "superseded"
		return nil
	}
	if planErr != nil {
		if errors.Is(planErr, ErrNotRunning) {
			cause = "not-running"
		}
		return planErr
	}
	// Respawn replaces the running process in place: stopping it first
	// would close the pane.
	// With a new chat the old one ends before its process does: what runs beside that process then reads a replaced
	// chat, never one whose terminal merely went.
	if order.New != "" {
		end := registry.Event{Kind: registry.End, Engine: plan.c.Engine, SessionID: plan.c.SessionID, Source: "replaced"}
		if _, err := reg.Record(ctx, end); err != nil {
			return err
		}
	}
	// The old process dies before the new one reports, and the old pane goes before its successor is recorded:
	// neither is recorded meanwhile, or a reader would find one gone and end the chat.
	none := ""
	ref := plan.ref
	_, err = reg.Set(ctx, plan.target.ChatID, registry.Patch{Terminal: &none, Host: &proc.Process{}})
	if err == nil {
		ref, err = plan.b.Respawn(ctx, ref, plan.cmd)
	}
	if err != nil {
		// the caller's cancel may be what failed the respawn: the rollback still runs
		undo := undoRestart(context.WithoutCancel(ctx), reg, chatID, order)
		owed = undo != nil
		return errors.Join(err, undo)
	}
	restarted, cause = true, "restarted"
	moved, err := finishRestart(ctx, reg, plan.c, plan.target, order, ref)
	if !moved {
		cause = "row-not-moved"
	}
	return err
}

// undoRestart puts back what a restart that replaced nothing took off the
// record: the chat runs on in its pane. The chat minted for it stays to be dropped.
func undoRestart(ctx context.Context, reg *registry.Registry, chatID string, order registry.ReloadOrder) error {
	c, err := reg.Get(ctx, chatID)
	if err != nil {
		return err
	}
	if order.New == "" {
		if c.Terminal == "" && c.HostPID == 0 {
			_, err = reg.Set(ctx, chatID, registry.Patch{Terminal: &order.Old.Terminal, Host: &proc.Process{PID: order.Old.PID, Start: order.Old.Start}})
		}
		return err
	}
	if !c.Running() && c.EndReason == "replaced" {
		_, err = reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: c.Engine, SessionID: c.SessionID})
	}
	return err
}

// finishRestart records that the pane ref runs target in c's stead, then ends
// the restart and queues the then messages in one write; moved is false when
// the record could not be written. A pane the row could not take leaves the
// restart in flight, for the next look to finish. The process restarted: the
// caller's cancel stops nothing here, and what fails is reported.
func finishRestart(ctx context.Context, reg *registry.Registry, c, target registry.Chat, order registry.ReloadOrder, ref terminal.Ref) (moved bool, _ error) {
	ctx = context.WithoutCancel(ctx)
	t := string(ref)
	row := registry.Patch{Terminal: &t, HostGone: order.Old.PID}
	if order.New == "" {
		row.Launch, row.Model, row.Effort = nonEmpty(order.Launch), nonEmpty(order.Model), nonEmpty(order.Effort)
		row.Directory, row.Home = nonEmpty(order.Directory), nonEmpty(order.Home)
	}
	_, rowErr := reg.Set(ctx, target.ChatID, row)
	setErr := rowErr
	if order.New != "" { // the old process is gone whatever the record of the new pane said
		_, err := replaced(ctx, reg, c, order.New, order.Hide) // unmoved schedules are logged there
		setErr = errors.Join(setErr, err)
	}
	if rowErr != nil {
		return false, setErr
	}
	moved = setErr == nil
	then := order.Then
	var prompt *registry.Mail
	if order.Old.Prompted {
		if len(then) > 1 { // the next one follows the turn of a prompt already given
			prompt = &registry.Mail{To: target, Body: then[0], FromLabel: "reload"}
		}
		then = then[1:]
	}
	mails := make([]registry.Mail, len(then))
	for i, body := range then {
		mails[i] = registry.Mail{To: target, Body: body, FromLabel: "reload"}
	}
	err := reg.FinishRestart(ctx, c.ChatID, order.At, prompt, mails)
	if len(mails) > 0 {
		err = errors.Join(err, worker.StartTurns(ctx, reg, target.ChatID))
	}
	return moved, errors.Join(setErr, err)
}

// healRestarts makes good the restarts whose worker died in the middle, which
// left a chat with no terminal on its record: one that had not replaced the
// pane's old process is undone, any other finished. What fails is logged and
// tried again by the next one to look. It reports whether it changed a chat.
func healRestarts(ctx context.Context, reg *registry.Registry) (healed bool) {
	flying, err := reg.InFlight(ctx)
	if err != nil {
		jsonlog.Error("reload", "cannot read every restart in flight", "error", err.Error())
	}
	for chatID, order := range flying {
		if proc.Alive(order.WorkerPID, order.WorkerStart) {
			continue
		}
		began := time.Now()
		took, cause, err := healRestart(context.WithoutCancel(ctx), reg, chatID, order)
		outcome, why := "done", ""
		switch {
		case err != nil:
			outcome, why = "failed", err.Error()
		case !took:
			outcome = "skipped"
		}
		healed = healed || took
		jsonlog.Info("reload", "restart of a worker that is gone", "chat", chatID, "successor", order.New, "worker", order.WorkerPID,
			"outcome", outcome, "cause", cause, "error", why, "ms", time.Since(began).Milliseconds())
	}
	return healed
}

func healRestart(ctx context.Context, reg *registry.Registry, chatID string, order registry.ReloadOrder) (took bool, cause string, err error) {
	me := proc.Process{PID: os.Getpid()}
	if me.Start, err = proc.Start(me.PID); err != nil {
		return false, "error", err
	}
	if took, err = reg.PassRestart(ctx, chatID, order, me); err != nil || !took {
		return took, "superseded", err
	}
	gone := proc.Process{PID: order.WorkerPID, Start: order.WorkerStart}
	order.WorkerPID, order.WorkerStart = me.PID, me.Start
	defer func() {
		if err != nil { // the next one to look tries again; a restart already ended has nothing to pass
			_, perr := reg.PassRestart(ctx, chatID, order, gone)
			err = errors.Join(err, perr)
		}
	}()
	c, err := reg.Get(ctx, chatID)
	if err != nil {
		return true, "error", err
	}
	target := c
	if order.New != "" {
		if target, err = reg.Get(ctx, order.New); err != nil {
			return true, "error", err
		}
	}
	if proc.Alive(order.Old.PID, order.Old.Start) {
		if err = undoRestart(ctx, reg, chatID, order); err == nil && order.New != "" {
			err = dropTarget(ctx, reg, order.New)
		}
		if err == nil {
			_, err = reg.EndRestart(ctx, chatID, order.At)
		}
		return true, "undone", err
	}
	// The new process may have told its own terminal already.
	_, err = finishRestart(ctx, reg, c, target, order, terminal.Ref(cmp.Or(target.Terminal, order.Old.Terminal)))
	return true, "finished", err
}

// dropTarget ends and hides the chat minted for a reload that will not happen.
func dropTarget(ctx context.Context, reg *registry.Registry, chatID string) error {
	c, err := reg.Get(ctx, chatID)
	if err != nil {
		return err
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: c.Engine, SessionID: c.SessionID, Source: "failed"}); err != nil {
		return err
	}
	at := time.Now().UnixMilli()
	_, err = reg.Set(ctx, chatID, registry.Patch{KilledAt: &at})
	return err
}
