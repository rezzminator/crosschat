package tools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// turnData is how a turn waited for ended: ask's result, and new's with wait.
type turnData struct {
	Outcome     string  `json:"outcome"` // answered | superseded | timeout | ended | undelivered | turn_error
	Answer      string  `json:"answer,omitempty"`
	Error       string  `json:"error,omitempty"`
	Interleaved []int64 `json:"interleaved,omitempty"` // other messages delivered to the chat during the wait
	// What the chat did meanwhile, from its transcript: tool calls, and one
	// condensed line an entry. TraceError says why that could not be read.
	Tools         int      `json:"tools"`
	Trace         []string `json:"trace,omitempty"`
	TraceError    string   `json:"trace_error,omitempty"`
	Engine        string   `json:"engine"`
	State         string   `json:"state"`
	WaitedSeconds float64  `json:"waited_seconds"`
}

type progressKey struct{}

// WithProgress has ask and new hand line each thing the awaited chat says or
// does, one condensed line an entry, as it comes.
func WithProgress(ctx context.Context, line func(string)) context.Context {
	return context.WithValue(ctx, progressKey{}, line)
}

// turnLog follows what a chat's transcript gains from the moment it is made.
type turnLog struct {
	src   transcript.Source
	next  int
	lines []string
	tools int
	err   error
	line  func(string)
	began time.Time
	// session is the one src was opened for; unplaced: its present end is not known yet.
	session  string
	unplaced bool
}

// startLog begins at the present end of c's transcript.
func startLog(ctx context.Context, c registry.Chat) *turnLog {
	l := &turnLog{began: time.Now(), session: c.SessionID}
	l.line, _ = ctx.Value(progressKey{}).(func(string))
	if l.open(c) {
		_, l.next, l.err = l.src.Entries(0)
	}
	// A transcript that could not be read now holds older entries the wait must not count.
	l.unplaced = l.err != nil && !errors.Is(l.err, transcript.ErrNotFound)
	return l
}

// open opens the transcript once there is one: a new chat's comes with its
// first turn.
func (l *turnLog) open(c registry.Chat) bool {
	if c.SessionID != l.session { // a successor's transcript is new: all of it counts
		l.src, l.next, l.unplaced, l.session = nil, 0, false, c.SessionID
	}
	if l.src != nil || c.Pending() {
		return l.src != nil
	}
	r, err := transcript.For(c.Engine)
	if err == nil {
		l.src, err = r.Open(c)
	}
	l.err = nil
	if err != nil {
		l.src = nil
		if !errors.Is(err, transcript.ErrNotFound) {
			l.err = err
		}
	}
	return l.src != nil
}

func (l *turnLog) read(c registry.Chat) {
	if !l.open(c) {
		return
	}
	entries, next, err := l.src.Entries(l.next)
	if l.err = err; err != nil {
		return
	}
	l.next = next
	if l.unplaced { // what it held at the first look is older than the wait
		l.unplaced = false
		return
	}
	for _, e := range entries {
		text := transcript.Condensed(e)
		if e.Role == transcript.RoleTool {
			l.tools++
		}
		l.lines = append(l.lines, text)
		if l.line != nil {
			l.line(text)
		}
	}
}

// into puts what l read, and c's state, into d.
func (l *turnLog) into(d *turnData, c registry.Chat) {
	l.read(c)
	d.Tools, d.Trace, d.Engine, d.State = l.tools, l.lines, c.Engine, c.State
	d.WaitedSeconds = time.Since(l.began).Round(time.Millisecond).Seconds()
	if l.err != nil {
		d.TraceError = l.err.Error()
	}
}

// awaitTurn waits for the end of the turn that took what reached chatID at
// deliveredAt (own its message, 0 none) and fills d; the error is one of
// ErrAskTimeout, ErrAskSuperseded, ErrAskTurnFailed and ErrNotRunning, nil
// when the turn answered.
func awaitTurn(ctx context.Context, reg *registry.Registry, chatID string, deliveredAt, own int64, settle time.Duration, deadline time.Time, log *turnLog, d *turnData) error {
	c, finished, err := pollSettled(ctx, reg, chatID, deliveredAt, settle, deadline, log.read)
	if err != nil {
		return err
	}
	log.into(d, c)
	if !finished {
		if !c.Running() {
			d.Outcome = "ended"
			return ErrNotRunning
		}
		d.Outcome = "timeout"
		return ErrAskTimeout
	}
	between, err := reg.DeliveredBetween(ctx, chatID, deliveredAt, max(c.LastAnswerAt, c.LastErrorAt), own)
	if err != nil {
		return err
	}
	for _, o := range between {
		d.Interleaved = append(d.Interleaved, o.ID)
	}
	switch {
	case c.LastErrorAt > deliveredAt && c.LastErrorAt >= c.LastAnswerAt:
		d.Outcome, d.Error = "turn_error", c.LastError
		return ErrAskTurnFailed
	case len(between) > 0:
		d.Outcome, d.Answer = "superseded", c.LastAnswer
		return ErrAskSuperseded
	}
	d.Outcome, d.Answer = "answered", c.LastAnswer
	return nil
}

// waitFlags are the seconds ask and new wait: the whole wait (0 no limit) and
// how long the chat must stay idle after its answer.
func waitFlags(tool string, timeout, settle *int, limit int) (deadline time.Time, rest time.Duration, err error) {
	s := AskSettle
	if timeout != nil {
		limit = *timeout
	}
	if settle != nil {
		s = *settle
	}
	if limit < 0 || s < 0 {
		return deadline, 0, fmt.Errorf("%s: timeout and settle are seconds, not negative", tool)
	}
	if most := int(math.MaxInt64 / int64(time.Second)); limit > most || s > most {
		return deadline, 0, fmt.Errorf("%s: timeout and settle are seconds, at most %d", tool, most)
	}
	if limit > 0 {
		deadline = time.Now().Add(time.Duration(limit) * time.Second)
	}
	return deadline, time.Duration(s) * time.Second, nil
}
