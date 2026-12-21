// Package waker delivers a host's pending mail through its engine's native
// route while the host runs, and keeps what the engine knows of its chats
// fresh in the registry.
//
//   - Run: the loop; Inject, the delivery it calls.
//   - watch.go: Watch, the `crosschat watch` line protocol of a plugin-hosted engine.
package waker

import (
	"context"
	"errors"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/envelope"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Inject hands text to one running chat; nil is the delivery.
type Inject func(ctx context.Context, c registry.Chat, text string) error

// Intervals of the loop; tests shorten them.
var (
	tick         = time.Second
	refreshEvery = 15 * time.Second
)

// Run first records the session a Resumer's host was started on, then
// delivers the mail of every running chat of eng on host through inject,
// once a tick, and refreshes those chats through eng every refreshEvery,
// first at once. It returns nil when the host is gone, ctx's error when ctx
// ends.
func Run(ctx context.Context, reg *registry.Registry, eng engine.Engine, host proc.Process, inject Inject) error {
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
		if err := Pass(ctx, reg, eng, host, inject, refresh); err != nil && ctx.Err() == nil {
			jsonlog.Error("waker", "pass failed", "engine", eng.Name(), "host_pid", host.PID, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Pass is one tick of Run: Reap, then for each running chat on host an
// optional refresh and the delivery of its claimed mail.
func Pass(ctx context.Context, reg *registry.Registry, eng engine.Engine, host proc.Process, inject Inject, refresh bool) error {
	if err := reg.Reap(ctx); err != nil {
		return err
	}
	chats, err := reg.OnHost(ctx, eng.Name(), host.PID, host.Start)
	if err != nil {
		return err
	}
	var errs error
	for _, c := range chats {
		if refresh {
			e, err := eng.Refresh(ctx, c)
			if err == nil && e.Kind != 0 {
				c, err = reg.Record(ctx, e)
			}
			errs = errors.Join(errs, err)
			if !c.Running() {
				continue
			}
		}
		errs = errors.Join(errs, deliver(ctx, reg, c, inject))
	}
	return errs
}

// deliver claims c's mail for the wake path and injects it as one text;
// success marks it delivered, failure releases it with the error's text.
func deliver(ctx context.Context, reg *registry.Registry, c registry.Chat, inject Inject) error {
	msgs, err := reg.Claim(ctx, c.ChatID, registry.ByWake)
	if err != nil || len(msgs) == 0 {
		return err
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
	return reg.Delivered(ctx, ids...)
}
