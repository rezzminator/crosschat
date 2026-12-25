// Package watch blocks on chats and prints one line per event, read from the
// registry after a Reap: IDLE when a chat stops owing an answer, EXIT when it
// ended, DEAD when its row is gone, and with Transitions SEEN, WORKING,
// BLOCKED and QUIET too. A target is a chat address or a glob over chat names.
package watch

import (
	"context"
	"errors"
	"fmt"
	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Options controls a watch; the zero value prints IDLE, EXIT, DEAD and ERROR.
type Options struct {
	IdleAfter   time.Duration // idle this long before IDLE is printed
	Poll        time.Duration // time between samples (the command line floors it at 1 s)
	OnIdle      string        // shell command run on IDLE
	OnExit      string        // shell command run on EXIT or DEAD
	Once        bool          // stop each target after its first IDLE
	Transitions bool          // print every state change after one SEEN line per target
	NoWorking   bool          // with Transitions: no WORKING lines, the last answer on IDLE lines
	QuietAfter  time.Duration // with Transitions: QUIET after a busy chat sat unchanged this long
}

// Result is what the targets ended on.
type Result struct {
	Ended  map[string]string // line name -> EXIT or DEAD
	Errors map[string]error  // line name -> the error its ERROR line reported
}

// unreadPolls is how many polls in a row a target may fail to be read
// before the watch says so with an ERROR line.
const unreadPolls = 3

// ErrBadTarget is a glob that does not parse.
var ErrBadTarget = errors.New("watch target is not a valid pattern")

// seat is one target's memory across polls.
type seat struct {
	name      string
	glob      bool
	chatID    string // the chat a named target first resolved to
	ended     bool
	seen      bool
	announced string // the last state key printed
	lastSeen  string // the previous poll's answer and error times
	idleDone  bool   // legacy rule: IDLE printed for this rest
	unread    int
	chat      registry.Chat
}

type run struct {
	reg    *registry.Registry
	out    io.Writer
	errOut io.Writer
	o      Options
	named  []*seat
	globs  []string
	glob   map[string]*seat // adopted chats by chat id
	res    Result
}

// Run watches targets until every named target ended (with a glob, until ctx
// ends), writing the event lines to out and each hook's output to errOut. A
// named target no chat matches at the start is an error (*address.ErrNotFound)
// before anything is printed.
func Run(ctx context.Context, reg *registry.Registry, out, errOut io.Writer, targets []string, o Options) (Result, error) {
	r := &run{reg: reg, out: out, errOut: errOut, o: o, glob: map[string]*seat{}, res: Result{Ended: map[string]string{}, Errors: map[string]error{}}}
	seen := map[string]bool{}
	for _, t := range targets {
		if seen[t] {
			continue
		}
		seen[t] = true
		if strings.ContainsAny(t, "*?[") {
			if _, err := path.Match(t, ""); err != nil {
				return r.res, fmt.Errorf("%w: %q: %v", ErrBadTarget, t, err)
			}
			r.globs = append(r.globs, t)
			continue
		}
		s := &seat{name: t}
		c, err := address.Resolve(ctx, reg, t)
		var none *address.ErrNotFound
		switch {
		case err == nil:
			s.chatID = c.ChatID
		case errors.As(err, &none) && o.Transitions:
			// first sight answers with SEEN dead
		default:
			return r.res, err
		}
		r.named = append(r.named, s)
	}
	for {
		if err := ctx.Err(); err != nil {
			return r.res, err
		}
		if err := r.poll(ctx); err != nil {
			return r.res, err
		}
		if r.finished() {
			return r.res, nil
		}
		t := time.NewTimer(o.Poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return r.res, ctx.Err()
		case <-t.C:
		}
	}
}

func (r *run) finished() bool {
	if len(r.globs) > 0 {
		return false
	}
	for _, s := range r.named {
		if !s.ended {
			return false
		}
	}
	for _, s := range r.glob {
		if !s.ended {
			return false
		}
	}
	return true
}

func (r *run) poll(ctx context.Context) error {
	if err := r.reg.Reap(ctx); err != nil {
		return fmt.Errorf("watch: reap: %w", err)
	}
	// keeps the state of a chat no hook reports on current; a fault is no end
	if _, err := adopt.Scan(ctx, r.reg); err != nil {
		jsonlog.Error("watch", "not every running engine process could be read", "error", err.Error())
	}
	for _, s := range r.named {
		if s.ended {
			continue
		}
		if err := r.sample(ctx, s); err != nil {
			return err
		}
	}
	if len(r.globs) == 0 {
		return nil
	}
	running, err := r.reg.Running(ctx)
	if err != nil {
		return fmt.Errorf("watch: list chats: %w", err)
	}
	claimed := map[string]bool{}
	for _, s := range r.named {
		claimed[s.chatID] = true
	}
	for _, c := range running {
		if claimed[c.ChatID] || r.glob[c.ChatID] != nil {
			continue
		}
		for _, g := range r.globs {
			if ok, _ := path.Match(g, c.DisplayName()); ok {
				r.glob[c.ChatID] = &seat{name: c.DisplayName(), glob: true, chatID: c.ChatID}
				break
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(r.glob)) {
		if s := r.glob[id]; !s.ended {
			if err := r.sample(ctx, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// state is what a chat's row says, in the watch's words.
type state struct {
	word        string // idle | working | blocked | ended
	err         string
	idleSeconds int64
	last        string
}

func stateOf(c registry.Chat, now time.Time) state {
	st := state{last: fmt.Sprintf("%d/%d", c.LastAnswerAt, c.LastErrorAt), idleSeconds: max(0, (now.UnixMilli()-c.UpdatedAt)/1000)}
	switch c.State {
	case registry.StateIdle:
		st.word = "idle"
		if c.LastErrorAt > 0 && c.LastErrorAt >= c.LastAnswerAt && c.LastErrorAt >= c.LastPromptAt {
			st.err = strings.Join(strings.Fields(c.LastError), " ")
		}
	case registry.StateBusy:
		st.word = "working"
	case registry.StateWaiting:
		st.word = "blocked"
	default:
		st.word = "ended"
	}
	return st
}

// sample reads one target once and prints what changed.
func (r *run) sample(ctx context.Context, s *seat) error {
	var c registry.Chat
	var err error
	if s.chatID != "" {
		c, err = r.reg.Get(ctx, s.chatID)
	} else {
		err = registry.ErrNoChat
	}
	switch {
	case errors.Is(err, registry.ErrNoChat):
		if r.o.Transitions && !s.seen {
			s.seen = true
			if err := r.say("SEEN %s dead", s.name); err != nil {
				return err
			}
			r.finish(s, "DEAD")
			return nil
		}
		return r.leave(s, "DEAD", registry.Chat{})
	case err != nil:
		if s.unread++; s.unread >= unreadPolls {
			s.ended = true
			r.res.Errors[s.name] = err
			return r.say("ERROR %s %s", s.name, strings.Join(strings.Fields(err.Error()), " "))
		}
		return nil
	}
	s.unread, s.chat = 0, c
	st := stateOf(c, time.Now())
	if r.o.Transitions && !s.seen {
		return r.snapshot(s, c, st)
	}
	if st.word == "ended" {
		return r.leave(s, "EXIT", c)
	}
	if r.o.Transitions {
		return r.transition(s, c, st)
	}
	// A turn that began and ended between two polls leaves a new answer: a new rest.
	previous := s.lastSeen
	s.lastSeen = st.last
	if st.word == "idle" {
		if previous != "" && st.last != previous {
			s.idleDone = false
		}
		if !s.idleDone && time.Duration(st.idleSeconds)*time.Second >= r.o.IdleAfter {
			s.idleDone = true
			return r.idle(s, c, st)
		}
	} else {
		s.idleDone = false
	}
	return nil
}

func (r *run) say(format string, args ...any) error {
	if _, err := fmt.Fprintf(r.out, format+"\n", args...); err != nil {
		return fmt.Errorf("watch: write event line: %w", err)
	}
	return nil
}

func (r *run) finish(s *seat, word string) {
	s.ended = true
	if !s.glob && word != "" {
		r.res.Ended[s.name] = word
	}
}

func (r *run) leave(s *seat, word string, c registry.Chat) error {
	r.finish(s, word)
	if err := r.say("%s %s", word, s.name); err != nil {
		return err
	}
	return r.hook(r.o.OnExit, s, c, "ended")
}

func (r *run) idle(s *seat, c registry.Chat, st state) error {
	suffix := ""
	if st.err != "" {
		suffix = " error=" + st.err
	}
	suffix += r.answerSuffix(c)
	if err := r.say("IDLE %s idle_seconds=%d%s", s.name, st.idleSeconds, suffix); err != nil {
		return err
	}
	if err := r.hook(r.o.OnIdle, s, c, "idle"); err != nil {
		return err
	}
	if r.o.Once {
		s.ended = true
	}
	return nil
}

// answerSuffix is the last answer's first line on an IDLE or SEEN line of a
// NoWorking monitor, one line however long the answer.
func (r *run) answerSuffix(c registry.Chat) string {
	if !r.o.NoWorking {
		return ""
	}
	first := ""
	for _, line := range strings.Split(c.LastAnswer, "\n") {
		if first = strings.Join(strings.Fields(line), " "); first != "" {
			break
		}
	}
	if first == "" {
		return ` answer_error="empty answer"`
	}
	const limit = 200
	if runes := []rune(first); len(runes) > limit {
		first = string(runes[:limit-1]) + "…"
	}
	return fmt.Sprintf(" answer=%q", first)
}

func (r *run) quiet(st state) bool {
	return r.o.Transitions && r.o.QuietAfter > 0 && st.word == "working" && time.Duration(st.idleSeconds)*time.Second >= r.o.QuietAfter
}

func (r *run) key(st state) string {
	switch {
	case st.word == "idle":
		return "idle:" + st.err
	case r.quiet(st):
		return "quiet"
	}
	return st.word
}

func (r *run) snapshot(s *seat, c registry.Chat, st state) error {
	s.seen = true
	line := fmt.Sprintf("SEEN %s %s", s.name, st.word)
	if st.word == "idle" {
		line += fmt.Sprintf(" idle_seconds=%d", st.idleSeconds)
		if st.err != "" {
			line += " error=" + st.err
		}
		line += r.answerSuffix(c)
	}
	if r.quiet(st) {
		line += fmt.Sprintf(" quiet_seconds=%d", st.idleSeconds)
	}
	if err := r.say("%s", line); err != nil {
		return err
	}
	if st.word == "ended" {
		r.finish(s, "EXIT")
		return nil
	}
	s.announced, s.lastSeen = r.key(st), st.last
	return nil
}

func (r *run) transition(s *seat, c registry.Chat, st state) error {
	previous := s.lastSeen
	s.lastSeen = st.last
	// A turn that began and ended between two polls leaves the chat at rest with
	// a new answer: say it worked, then judge the rest anew.
	if st.word == "idle" && strings.HasPrefix(s.announced, "idle:") && st.last != previous {
		if !r.o.NoWorking {
			if err := r.say("WORKING %s", s.name); err != nil {
				return err
			}
		}
		s.announced = "working"
	}
	key := r.key(st)
	if st.word == "idle" {
		if time.Duration(st.idleSeconds)*time.Second < r.o.IdleAfter || key == s.announced {
			return nil
		}
		s.announced = key
		return r.idle(s, c, st)
	}
	if key == s.announced {
		return nil
	}
	s.announced = key
	switch {
	case key == "quiet":
		return r.say("QUIET %s quiet_seconds=%d", s.name, st.idleSeconds)
	case r.o.NoWorking && key == "working":
		return nil
	}
	return r.say("%s %s", strings.ToUpper(st.word), s.name)
}

// hook runs command under sh with the chat's facts in its environment and
// waits for it; its output goes to errOut. A failing hook is reported there
// and never stops the watch.
func (r *run) hook(command string, s *seat, c registry.Chat, state string) error {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	st := stateOf(c, time.Now())
	cmd := exec.Command("sh", "-c", command)
	cmd.Env = append(os.Environ(),
		"CROSSCHAT_CHAT_NAME="+s.name,
		"CROSSCHAT_CHAT_STATE="+state,
		"CROSSCHAT_CHAT_ENGINE="+c.Engine,
		"CROSSCHAT_CHAT_SESSION_ID="+c.SessionID,
		"CROSSCHAT_CHAT_TERMINAL="+c.Terminal,
		"CROSSCHAT_CHAT_ERROR="+st.err,
		"CROSSCHAT_CHAT_IDLE_SECONDS="+strconv.FormatInt(st.idleSeconds, 10),
	)
	cmd.Stdout, cmd.Stderr = r.errOut, r.errOut
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(r.errOut, "crosschat watch: hook failed: %v\n", err)
	}
	return nil
}
