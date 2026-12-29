// Package adopt brings the chats that were open before crosschat's hooks
// were installed into the registry: it reads this user's engine processes
// and the engines' own stores, and types or starts nothing.
//
//   - Scan: this file.
//   - claim.go: claim, the chat whose recorded process is a launcher above its engine.
//   - stored.go: Stored, a session closed before crosschat saw it; Homes, where engines keep theirs.
package adopt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// Fresh is how long a scan's result stands for the next one of this process.
var Fresh = 2 * time.Second

// errHidden is an engine process whose environment this user may not read:
// whose chat it runs, if any, cannot be told.
var errHidden = errors.New("its environment cannot be read")

var last struct {
	sync.Mutex
	reg     *registry.Registry
	at      time.Time
	unnamed []error
	err     error
}

// Scan records every interactive chat of this user whose process has not
// loaded crosschat, and what changed in one recorded before. It leaves alone
// a process with another HOME or another crosschat state (it belongs to
// another registry) and one with CROSSCHAT_OFF=1. unnamed says, per process,
// why its session cannot be told: not yet, or an environment this user may not
// read; err is what else could not be read.
func Scan(ctx context.Context, reg *registry.Registry) (unnamed []error, err error) {
	last.Lock()
	defer last.Unlock()
	if last.reg == reg && time.Since(last.at) < Fresh {
		return last.unnamed, last.err
	}
	last.unnamed, last.err = scan(ctx, reg)
	last.reg, last.at = reg, time.Now()
	return last.unnamed, last.err
}

func scan(ctx context.Context, reg *registry.Registry) (unnamed []error, err error) {
	state, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	procs, err := proc.Matching(func(args []string) bool {
		_, a := adopterOf(args)
		return a != nil
	})
	if err != nil {
		return nil, err
	}
	var errs error
	for _, p := range procs {
		name, a := adopterOf(p.Args)
		if a == nil || proc.Forked(p) {
			continue
		}
		err := one(ctx, reg, name, a, p, state)
		switch {
		case errors.Is(err, engine.ErrNoSession):
			unnamed = append(unnamed, fmt.Errorf("%s process %d: %w", name, p.PID, err))
		case err == nil || errors.Is(err, proc.ErrNoProcess) || !proc.Alive(p.PID, p.Start): // one that ended meanwhile is no chat
		case errors.Is(err, errHidden) && systemProgram(p.PID): // a script in a .claude folder, say
		case errors.Is(err, errHidden):
			unnamed = append(unnamed, fmt.Errorf("%s process %d: %w", name, p.PID, err))
		default:
			errs = errors.Join(errs, fmt.Errorf("read the chat of %s process %d: %w", name, p.PID, err))
		}
	}
	return unnamed, errs
}

// systemProgram reports whether pid runs one of macOS's own programs, whose
// environment it withholds and none of which is an engine. An engine a script
// starts is a process of its own.
func systemProgram(pid int) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	path, err := proc.Executable(pid)
	return err == nil && slices.ContainsFunc([]string{"/bin/", "/sbin/", "/usr/bin/", "/usr/sbin/", "/usr/libexec/", "/System/"},
		func(dir string) bool { return strings.HasPrefix(path, dir) })
}

// Host records the chat of the one engine process host, as Scan does of all.
func Host(ctx context.Context, reg *registry.Registry, host proc.Process) error {
	name, a := adopterOf(host.Args)
	if a == nil {
		return nil
	}
	state, err := paths.StateDir()
	if err != nil {
		return err
	}
	return one(ctx, reg, name, a, host, state)
}

func adopterOf(args []string) (string, engine.Adopter) {
	for _, name := range registry.Engines {
		if eng, err := engine.For(name); err == nil {
			if a, ok := eng.(engine.Adopter); ok && a.Candidate(args) {
				return name, a
			}
		}
	}
	return "", nil
}

// environment is how one reads a process's environment: a test ends the
// process between the listing and that read.
var environment = proc.Env

// ancestors is how one reads an adapter's parents: a test ends the adapter
// between its lookup and that read.
var ancestors = proc.Ancestors

// one records the chat of process p, when it is ours and has none loaded.
func one(ctx context.Context, reg *registry.Registry, name string, a engine.Adopter, p proc.Process, state string) error {
	env, err := environment(p.PID)
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w: %w", errHidden, err)
	}
	if err != nil {
		return err
	}
	getenv := func(k string) string { return env[k] }
	theirs, err := paths.StateDirOf(getenv)
	if err != nil || theirs != state || env["HOME"] != os.Getenv("HOME") || env["CROSSCHAT_OFF"] == "1" {
		return nil // it answers to another registry, or to none
	}
	if err := claim(ctx, reg, name, a, p, env); err != nil {
		return err
	}
	adapter, err := reg.Adapter(ctx, name, p)
	if err != nil {
		return err
	}
	if adapter.PID != 0 { // a server chats share may only deliver this one's mail
		up, err := ancestors(adapter.PID)
		// An adapter that ended meanwhile says nothing of p's own life.
		if err != nil && !errors.Is(err, proc.ErrNoProcess) {
			return err
		}
		if slices.ContainsFunc(up, func(a proc.Process) bool { return a.PID == p.PID }) {
			return learnLaunch(ctx, reg, name, a, p, env, getenv)
		}
	}
	dir, dirErr := proc.Dir(p.PID)
	found, err := a.Adopt(engine.Running{Process: p, Env: env, Dir: dir})
	if errors.Is(err, engine.ErrNotAChat) {
		return nil
	}
	if errors.Is(err, engine.ErrNoSession) && found.Event.Engine != "" {
		return errors.Join(unstarted(ctx, reg, found, p, getenv), dirErr)
	}
	if err != nil {
		return errors.Join(err, dirErr)
	}
	e := found.Event
	e.HostPID, e.HostStart, e.Read = p.PID, p.Start, true
	if e.BornAt == 0 {
		if began, err := proc.StartedAt(p.Start); err == nil {
			e.BornAt = began.UnixMilli()
		}
	}
	c, held, err := place(ctx, reg, &e, getenv)
	if err != nil || e.Kind == 0 {
		return err
	}
	if err := say(&e, c); err != nil {
		return err
	}
	if c.Terminal == "" || c.HostPID != p.PID || c.HostStart != p.Start {
		ref, err := terminal.Of(ctx, p, getenv)
		if err != nil {
			return err
		}
		e.Terminal = string(ref)
	}
	if !held || e.Kind != registry.Refresh || !same(c, e) {
		if c, err = reg.Record(ctx, e); err != nil {
			return err
		}
	}
	return keepLaunch(ctx, reg, c, found.Launch)
}

// unstarted records the chat of p, an engine process that names a session only
// with its first prompt: the chat crosschat started in it, else one of its own
// under a stand-in session made of p, so that two scans record one chat.
func unstarted(ctx context.Context, reg *registry.Registry, found engine.Found, p proc.Process, getenv func(string) string) error {
	e := found.Event
	chats, err := reg.OnHost(ctx, e.Engine, p.PID, p.Start)
	if err != nil || len(chats) > 1 {
		return err
	}
	e.Kind, e.SessionID = registry.Refresh, registry.PendingSession(fmt.Sprintf("%d-%s", p.PID, p.Start))
	e.HostPID, e.HostStart, e.Read, e.Directory = p.PID, p.Start, true, found.Launch.Dir
	began, err := proc.StartedAt(p.Start)
	if err != nil {
		return err
	}
	e.BornAt = began.UnixMilli()
	var c registry.Chat
	if len(chats) == 1 {
		c = chats[0]
		if !c.Pending() || c.Terminal != "" {
			return keepLaunch(ctx, reg, c, found.Launch)
		}
		e.SessionID = c.SessionID
	} else if c, err = startedIn(ctx, reg, e, getenv("CROSSCHAT_CHAT")); err != nil {
		return err
	}
	if c.ChatID != "" && !c.Running() {
		if c.HostPID == p.PID && c.HostStart == p.Start || began.UnixMilli() < c.EndedAt-1000 { // a start time is that coarse
			return nil // the process is on its way out
		}
		e.Kind, e.Source = registry.Start, "startup"
	}
	if c.ChatID != "" {
		e.SessionID = c.SessionID
	}
	if c.Terminal == "" {
		ref, err := terminal.Of(ctx, p, getenv)
		if err != nil {
			return err
		}
		e.Terminal = string(ref)
	}
	if c, err = reg.Record(ctx, e); err != nil {
		return err
	}
	return keepLaunch(ctx, reg, c, found.Launch)
}

// startedIn is the chat the process of e was started for, chatID, while that
// waits for a process; else the one a scan recorded for this process before;
// the zero Chat when there is none.
func startedIn(ctx context.Context, reg *registry.Registry, e registry.Event, chatID string) (registry.Chat, error) {
	if chatID != "" {
		c, err := reg.Get(ctx, chatID)
		if err != nil && !errors.Is(err, registry.ErrNoChat) {
			return registry.Chat{}, err
		}
		here := c.HostPID == e.HostPID && c.HostStart == e.HostStart
		if err == nil && c.Engine == e.Engine && c.Pending() && c.EndReason != "replaced" && (here || c.HostPID == 0 || !proc.Alive(c.HostPID, c.HostStart)) {
			return c, nil
		}
	}
	c, _, err := reg.BySession(ctx, e.Engine, e.SessionID)
	return c, err
}

// learnLaunch keeps how p was started for the one chat it runs, whose own
// events tell everything else of it and no hook tells this, nor of a chat
// that waits for its first prompt.
func learnLaunch(ctx context.Context, reg *registry.Registry, name string, a engine.Adopter, p proc.Process, env map[string]string, getenv func(string) string) error {
	chats, err := reg.OnHost(ctx, name, p.PID, p.Start)
	if err != nil || len(chats) > 1 {
		return err
	}
	if _, starts := a.(engine.Starter); len(chats) == 0 && !starts {
		return nil
	}
	if len(chats) == 1 && chats[0].Launch != "" && !(chats[0].Pending() && chats[0].Terminal == "") {
		return nil
	}
	dir, dirErr := proc.Dir(p.PID)
	found, err := a.Adopt(engine.Running{Process: p, Env: env, Dir: dir})
	if errors.Is(err, engine.ErrNotAChat) {
		return nil
	}
	if errors.Is(err, engine.ErrNoSession) && found.Event.Engine != "" {
		return errors.Join(unstarted(ctx, reg, found, p, getenv), dirErr)
	}
	if err != nil {
		return errors.Join(err, dirErr)
	}
	if len(chats) == 0 {
		return nil // its own hooks report it
	}
	return keepLaunch(ctx, reg, chats[0], found.Launch)
}

// keepLaunch stores spec as how c was started, unless that is known.
func keepLaunch(ctx context.Context, reg *registry.Registry, c registry.Chat, spec launch.Spec) error {
	if c.Launch != "" {
		return nil
	}
	raw := spec.Encode()
	_, err := reg.Set(ctx, c.ChatID, registry.Patch{Launch: &raw})
	return err
}

// place decides what e tells the registry: its Kind, and the chat it is
// about when one is held. A Kind of 0 is nothing.
func place(ctx context.Context, reg *registry.Registry, e *registry.Event, getenv func(string) string) (registry.Chat, bool, error) {
	c, held, err := reg.BySession(ctx, e.Engine, e.SessionID)
	if err != nil {
		return c, false, err
	}
	here := c.HostPID == e.HostPID && c.HostStart == e.HostStart
	switch {
	case held && c.Running() && (here || c.HostPID == 0):
		e.Kind = registry.Refresh
		return c, true, nil
	case held && here && c.EndReason != "replaced":
		return c, true, nil // the process reported its own end and is on its way out
	case held && c.Running() && proc.Alive(c.HostPID, c.HostStart):
		return c, true, nil // open in two processes: the one recorded keeps it
	case held: // the session was resumed in this process
		e.Kind, e.Source = registry.Start, "resume"
		return c, true, nil
	}
	if e.Engine == "claude" { // one session at a time, listed as it changes: a /clear
		chats, err := reg.OnHost(ctx, e.Engine, e.HostPID, e.HostStart)
		if err != nil {
			return c, false, err
		}
		if len(chats) == 1 {
			e.Kind, e.Source = registry.Start, "clear"
			return chats[0], true, nil
		}
	}
	e.Kind = registry.Refresh
	if e.ChatID = getenv("CROSSCHAT_CHAT"); e.ChatID != "" {
		e.Kind, e.Source = registry.Start, "startup"
	}
	return registry.Chat{Engine: e.Engine, SessionID: e.SessionID, Home: e.Home, TranscriptPath: e.TranscriptPath}, false, nil
}

// tick is how far a file's time may lag the clock: the kernel stamps a write
// with its last timer tick.
const tick = 10 * time.Millisecond

// say adds what the chat's transcript says to e, unless the file has not
// changed since the chat was last written. A chat with no transcript yet has
// said nothing.
func say(e *registry.Event, c registry.Chat) error {
	c.Engine, c.SessionID, c.Home = e.Engine, e.SessionID, e.Home
	if e.TranscriptPath != "" {
		c.TranscriptPath = e.TranscriptPath
	} else if e.Kind == registry.Start {
		c.TranscriptPath = ""
	}
	r, err := transcript.For(e.Engine)
	if err != nil {
		return err
	}
	if c.TranscriptPath == "" {
		c.TranscriptPath, err = r.Locate(e.Home, e.SessionID)
		if errors.Is(err, transcript.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		e.TranscriptPath = c.TranscriptPath
	} else if info, err := os.Stat(c.TranscriptPath); err == nil && e.Kind == registry.Refresh && e.Engine != "opencode" && info.ModTime().Add(tick).UnixMilli() < c.UpdatedAt {
		return nil
	}
	e.At = time.Now() // before the read: what is written after it is read next time
	f, err := r.Facts(c)
	if errors.Is(err, transcript.ErrNotFound) { // the path is known before the file is written
		return nil
	}
	if err != nil {
		return err
	}
	e.Said = registry.Said{Prompt: f.Prompt, PromptAt: f.PromptAt, Answer: f.Answer, AnswerAt: f.AnswerAt}
	if e.State == "" {
		switch f.Turn {
		case transcript.TurnOpen:
			e.State = registry.StateBusy
		case transcript.TurnEnded:
			e.State = registry.StateIdle
		}
	}
	for _, field := range []struct {
		dst *string
		src string
	}{{&e.Directory, f.Directory}, {&e.Model, f.Model}, {&e.Effort, f.Effort}} {
		if field.src != "" {
			*field.dst = field.src
		}
	}
	return nil
}

// same reports whether e tells nothing new about c.
func same(c registry.Chat, e registry.Event) bool {
	for _, f := range [][2]string{{c.State, e.State}, {c.WaitingFor, e.WaitingFor}, {c.Wake, e.Wake},
		{c.Terminal, e.Terminal}, {c.Directory, e.Directory}, {c.TranscriptPath, e.TranscriptPath}, {c.Model, e.Model}, {c.Effort, e.Effort}} {
		if f[1] != "" && f[0] != f[1] {
			return false
		}
	}
	if name := registry.CleanName(e.Name); name != "" && name != c.Name && c.Takes(e.NameSource) {
		return false
	}
	return c.HostPID == e.HostPID && e.Said.PromptAt <= c.LastPromptAt && e.Said.AnswerAt <= c.LastAnswerAt
}
