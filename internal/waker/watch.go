package waker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/rezzminator/crosschat/internal/capture"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// ackTimeout bounds the wait for the plugin's ack of one inject.
var ackTimeout = 10 * time.Second

// line is one JSON line either way; op names it, the rest is per op.
type line struct {
	Op      string `json:"op"`
	ID      int64  `json:"id,omitempty"`
	Session string `json:"session,omitempty"`
	Text    string `json:"text,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Arg     string `json:"arg,omitempty"`
	Model   string `json:"model,omitempty"`
	Variant string `json:"variant,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	Error   string `json:"error,omitempty"`
	NoRoute bool   `json:"no_route,omitempty"` // of an ack: nothing was done, only the input can do it
	Held    bool   `json:"held,omitempty"`     // of an ack: nothing was done, the input holds a draft
	// of an ack: nothing was done, the process shows another session than the line's
	OtherSession bool `json:"other_session,omitempty"`
}

// watcher is one `crosschat watch`: the inject lines it writes and the acks
// it waits for.
type watcher struct {
	mu      sync.Mutex // guards out, next and acks
	out     io.Writer
	next    int64
	acks    map[int64]chan line
	timeout time.Duration
	engine  string // names the engine in an ErrNoRoute
}

// Watch runs the line protocol of a plugin-hosted engine on host: event lines
// from in go to capture, ack lines to the inject waiting for them, inject
// lines go to out. At the end of in it records End (reason exit) for every
// running chat of host and returns.
func Watch(ctx context.Context, reg *registry.Registry, eng engine.Engine, host proc.Process, in io.Reader, out io.Writer) error {
	w := &watcher{out: out, acks: map[int64]chan line{}, timeout: ackTimeout, engine: eng.Name()}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, reg, eng, host, w.inject, w.do) }()

	reader := bufio.NewReaderSize(in, 64<<10)
	var readErr error
	for {
		raw, err := readLine(reader, capture.MaxHookInput)
		if errors.Is(err, errLineTooLong) {
			jsonlog.Error("watch", "line over the size limit dropped", "engine", eng.Name(), "limit", capture.MaxHookInput)
			continue
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			jsonlog.Error("watch", "malformed line", "engine", eng.Name(), "error", err.Error())
			continue
		}
		if l.Op == "ack" {
			w.ack(l)
			continue
		}
		if err := capture.Line(ctx, reg, eng.Name(), host, raw); err != nil {
			jsonlog.Error("watch", "line not recorded", "engine", eng.Name(), "op", l.Op, "error", err.Error())
		}
	}
	cancel()
	<-done
	endErr := endAll(context.WithoutCancel(ctx), reg, eng.Name(), host)
	if readErr != nil {
		readErr = fmt.Errorf("watch %s: read: %w", eng.Name(), readErr)
	}
	return errors.Join(readErr, endErr)
}

// errLineTooLong marks a line over the limit, read to its end and dropped.
var errLineTooLong = errors.New("line too long")

// readLine reads one line without its newline. A line over limit bytes is
// read to its end and dropped with errLineTooLong, so one oversized line never
// ends the protocol; io.EOF ends it (a last line with no newline still counts).
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	over := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !over {
			if len(buf)+len(chunk) > limit+1 {
				over, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err != nil && (!errors.Is(err, io.EOF) || (len(buf) == 0 && !over)):
			return nil, err
		case over:
			return nil, errLineTooLong
		}
		return bytes.TrimSuffix(buf, []byte("\n")), nil
	}
}

// endAll records End with reason exit for every running chat of engine on host.
func endAll(ctx context.Context, reg *registry.Registry, engineName string, host proc.Process) error {
	chats, err := reg.OnHost(ctx, engineName, host.PID, host.Start)
	if err != nil {
		return err
	}
	var errs error
	for _, c := range chats {
		_, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: engineName, SessionID: c.SessionID, Source: "exit"})
		errs = errors.Join(errs, err)
	}
	return errs
}

// inject writes one inject line, carrying the row's model and effort, and
// waits for its ack. A model with no provider/model slash is not sent.
func (w *watcher) inject(ctx context.Context, c registry.Chat, text string) error {
	l := line{Op: "inject", Session: c.SessionID, Text: text, Variant: c.Effort}
	if strings.Contains(c.Model, "/") {
		l.Model = c.Model
	}
	return w.roundTrip(ctx, l)
}

// do writes one do line (interrupt, rename, select, stop, command) and waits for its ack.
func (w *watcher) do(ctx context.Context, c registry.Chat, kind, arg string) error {
	return w.roundTrip(ctx, line{Op: "do", Session: c.SessionID, Kind: kind, Arg: arg})
}

// roundTrip writes l with a fresh id and waits for the plugin's ack of it.
func (w *watcher) roundTrip(ctx context.Context, l line) error {
	w.mu.Lock()
	w.next++
	id := w.next
	l.ID = id
	ch := make(chan line, 1)
	w.acks[id] = ch
	raw, err := json.Marshal(l)
	if err == nil {
		_, err = w.out.Write(append(raw, '\n'))
	}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.acks, id)
		w.mu.Unlock()
	}()
	what := fmt.Sprintf("%s %d into session %s", l.Op, id, l.Session)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	timer := time.NewTimer(w.timeout)
	defer timer.Stop()
	select {
	case a := <-ch:
		if !a.OK {
			if a.Error == "" {
				a.Error = "refused without a reason"
			}
			if a.Held {
				return engine.ErrInputHeld
			}
			if a.OtherSession {
				return fmt.Errorf("%s: %w: %s", what, engine.ErrOtherSession, a.Error)
			}
			if a.NoRoute {
				return &engine.ErrNoRoute{Engine: w.engine, What: "run " + l.Arg, Why: a.Error}
			}
			return fmt.Errorf("%s: %s", what, a.Error)
		}
		return nil
	case <-timer.C:
		// the line went out, so it may have been done: never sent or typed again
		return fmt.Errorf("%s: %w: no ack in %s", what, terminal.ErrUnconfirmed, w.timeout)
	case <-ctx.Done():
		return fmt.Errorf("%s: %w: %w", what, terminal.ErrUnconfirmed, ctx.Err())
	}
}

// ack hands an ack line to the inject waiting for it; an ack nobody waits
// for (late, or unknown id) is logged.
func (w *watcher) ack(l line) {
	w.mu.Lock()
	ch := w.acks[l.ID]
	w.mu.Unlock()
	if ch == nil {
		jsonlog.Error("watch", "ack for no waiting inject", "id", l.ID)
		return
	}
	select {
	case ch <- l:
	default: // a second ack of one inject
		jsonlog.Error("watch", "duplicate ack", "id", l.ID)
	}
}
