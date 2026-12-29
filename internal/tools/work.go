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
		for _, id := range ids {
			errs = errors.Join(errs, reg.Release(context.WithoutCancel(ctx), id, why.Error()))
		}
		_, rerr := reg.Record(context.WithoutCancel(ctx), registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID, Error: why.Error()})
		return errors.Join(why, errs, rerr)
	}
	text, err := envelope.Messages(ctx, reg, msgs)
	if err != nil {
		return release(err)
	}
	_, launcher, err := launcherOf(c.Engine)
	if err != nil {
		return release(err)
	}
	spec, err := launch.Decode(c.Launch)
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
	if err != nil || !ok || o.Live(time.Now()) {
		return o, ok, err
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

// WorkReload is `work reload`: it waits for the pane chat's turn to end (not
// when forced), asking the engine at each look, then claims the chat's pending
// order and restarts the pane resuming its session or, for a new chat, as the
// one minted for it (the old one ends replaced, hidden with hide). The row
// takes the order's launch and home only once the pane restarted. The first
// then text is the restarted process's first prompt, the others follow it turn
// by turn. A worker whose order another one took does nothing.
func WorkReload(ctx context.Context, reg *registry.Registry, chatID string) (err error) {
	began := time.Now()
	var order registry.ReloadOrder
	claimed, restarted, cause := false, false, "error"
	defer func() {
		if claimed { // the order is spent, restarted or not; a newer one stays
			if _, _, derr := reg.ClaimReload(context.WithoutCancel(ctx), chatID, order.At); derr != nil {
				err = errors.Join(err, derr)
			}
		}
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
	_, err = waitIdle(ctx, reg, chatID, workerPoll, reloadLimit, func(c registry.Chat) bool {
		order, pending, lookErr = reg.PendingReload(ctx, chatID)
		if lookErr != nil || !pending || order.Taken {
			ready = true
			return true
		}
		if order.WorkerPID != pid && (order.WorkerPID == 0 || !proc.Alive(order.WorkerPID, order.WorkerStart)) {
			if _, _, lookErr = reg.HoldReload(ctx, chatID, order.At, pid, start, false); lookErr != nil {
				ready = true
				return true
			}
		}
		// Another worker's restart is in flight: the pane's old process is gone, the new one not recorded.
		if c.Hosting == registry.HostingPane && c.Running() && c.Terminal == "" && c.HostPID == 0 {
			ready = false
			return false
		}
		if order.Force || !c.Running() {
			ready = true
			return true
		}
		eng, _, err := launcherOf(c.Engine)
		if err == nil {
			c, err = waker.Refresh(ctx, reg, eng, c)
		}
		if err != nil && err.Error() != refused {
			refused = err.Error()
			jsonlog.Error("reload", "cannot tell whether the chat's turn ended", "chat", chatID, "error", refused)
		}
		ready = c.State == registry.StateIdle
		return ready
	})
	if err = errors.Join(err, lookErr); err != nil {
		return err
	}
	if !pending || order.Taken {
		cause = "superseded"
		return nil
	}
	if !ready {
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
	if order, claimed, err = reg.HoldReload(ctx, chatID, order.At, pid, start, true); err != nil {
		return err
	}
	if !claimed {
		cause = "superseded"
		return nil
	}
	c, err := reg.Get(ctx, chatID)
	if err != nil {
		return err
	}
	if !c.Running() {
		cause = "not-running"
		return fmt.Errorf("reload chat %s: %w", chatID, ErrNotRunning)
	}
	newID, hide, then := order.New, order.Hide, order.Then
	b, ref, err := paneOf(c)
	if err != nil {
		return err
	}
	target := c
	if newID == "" { // in memory alone until the pane restarted
		target.Launch = cmp.Or(order.Launch, c.Launch)
		target.Model, target.Effort = cmp.Or(order.Model, c.Model), cmp.Or(order.Effort, c.Effort)
		target.Directory, target.Home = cmp.Or(order.Directory, c.Directory), cmp.Or(order.Home, c.Home)
	} else {
		if target, err = reg.Get(ctx, newID); err != nil {
			return err
		}
		if keepsName(c) {
			target.Name = c.Name
		}
	}
	_, launcher, err := launcherOf(target.Engine)
	if err != nil {
		return err
	}
	spec, err := launch.Decode(target.Launch)
	if err != nil {
		return err
	}
	// The then text is the restarted process's first prompt, so its turn starts
	// at once, waiting for no adapter to load. An engine that cannot resume with a prompt gets it as mail.
	prompt := ""
	if len(then) > 0 {
		prompt = then[0]
	}
	tc, err := launcher.Interactive(target, spec, prompt)
	var noRoute *engine.ErrNoRoute
	if errors.As(err, &noRoute) && prompt != "" {
		prompt = ""
		tc, err = launcher.Interactive(target, spec, "")
	}
	if err != nil {
		return err
	}
	// Respawn replaces the running process in place: stopping it first
	// would close the pane.
	// With newID the chat ends before its process does: what runs beside that process then reads a replaced
	// chat, never one whose terminal merely went.
	old := registry.Event{Engine: c.Engine, SessionID: c.SessionID}
	if newID != "" {
		end := old
		end.Kind, end.Source = registry.End, "replaced"
		if _, err := reg.Record(ctx, end); err != nil {
			return err
		}
	}
	// The old process dies before the new one reports, and the old pane goes before its successor is recorded:
	// neither is recorded meanwhile, or a reader would find one gone and end the chat.
	none := ""
	_, err = reg.Set(ctx, target.ChatID, registry.Patch{Terminal: &none, Host: &proc.Process{}})
	if err == nil {
		ref, err = b.Respawn(ctx, ref, prepare(tc, target, spec))
	}
	if err != nil {
		_, restored := reg.Set(context.WithoutCancel(ctx), target.ChatID, registry.Patch{Terminal: &target.Terminal,
			Host: &proc.Process{PID: target.HostPID, Start: target.HostStart}})
		err = errors.Join(err, restored)
		if newID != "" { // nothing was replaced: the chat runs on
			old.Kind = registry.Start
			// the caller's cancel may be what failed the respawn: the rollback still runs
			_, revived := reg.Record(context.WithoutCancel(ctx), old)
			err = errors.Join(err, revived)
		}
		return err
	}
	// The process restarted: the caller's cancel stops nothing from here on, what fails is reported, and the then
	// messages are still queued.
	ctx = context.WithoutCancel(ctx)
	t := string(ref)
	moved := registry.Patch{Terminal: &t, HostGone: c.HostPID}
	if newID == "" {
		moved.Launch, moved.Model, moved.Effort = nonEmpty(order.Launch), nonEmpty(order.Model), nonEmpty(order.Effort)
		moved.Directory, moved.Home = nonEmpty(order.Directory), nonEmpty(order.Home)
	}
	restarted, cause = true, "restarted"
	_, setErr := reg.Set(ctx, target.ChatID, moved)
	if newID != "" { // the old process is gone whatever the record of the new pane said
		_, err := replaced(ctx, reg, c, newID, hide) // unmoved schedules are logged there
		setErr = errors.Join(setErr, err)
	}
	if setErr != nil {
		cause = "row-not-moved"
	}
	var after int64
	if prompt != "" && len(then) > 1 { // the next one follows the turn of a prompt already given
		if after, err = reg.Post(ctx, registry.Mail{To: target, Body: prompt, FromLabel: "reload"}); err != nil {
			return errors.Join(setErr, err)
		}
		if err := reg.Delivered(ctx, after); err != nil {
			return errors.Join(setErr, err)
		}
	}
	if prompt != "" {
		then = then[1:]
	}
	return errors.Join(setErr, postChain(ctx, reg, target, nil, "reload", after, then))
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
