package adopt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// sessionID is a whole session id: Claude Code's, Codex's and omp's, or OpenCode's.
var sessionID = regexp.MustCompile(`^(ses_[0-9A-Za-z]+|[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)

// homesListed is how many ended chats Homes looks through.
const homesListed = 100000

// Homes are each engine's homes crosschat knows: the one this process sees
// and every home a chat ran in. An error leaves the first kind.
func Homes(ctx context.Context, reg *registry.Registry) (map[string][]string, error) {
	homes := map[string][]string{}
	seen := map[string]bool{}
	add := func(name, home string) {
		if home != "" && !seen[name+"\x00"+home] {
			seen[name+"\x00"+home] = true
			homes[name] = append(homes[name], home)
		}
	}
	for _, name := range registry.Engines {
		add(name, engine.Home(name))
	}
	running, err := reg.Running(ctx)
	if err != nil {
		return homes, err
	}
	ended, err := reg.Ended(ctx, homesListed)
	if err != nil {
		return homes, err
	}
	for _, c := range append(running, ended...) {
		add(c.Engine, c.Home)
	}
	return homes, nil
}

// Stored records the session with the whole id session, closed before
// crosschat could see it, as an ended chat: found by its transcript in a
// home crosschat knows. false when none holds it, or session is no such id.
func Stored(ctx context.Context, reg *registry.Registry, session string) (registry.Chat, bool, error) {
	if !sessionID.MatchString(session) {
		return registry.Chat{}, false, nil
	}
	homes, err := Homes(ctx, reg)
	if err != nil {
		return registry.Chat{}, false, err
	}
	var errs error
	for _, name := range registry.Engines {
		if (name == "opencode") != strings.HasPrefix(session, "ses_") {
			continue
		}
		for _, home := range homes[name] {
			e, err := stored(name, home, session)
			if err == nil {
				c, err := reg.Record(ctx, e)
				if err == nil && home != engine.Home(name) && !c.Running() {
					c, err = pinHome(ctx, reg, c)
				}
				return c, err == nil, err
			}
			if !errors.Is(err, transcript.ErrNotFound) {
				errs = errors.Join(errs, fmt.Errorf("look for session %s in %s: %w", session, home, err))
			}
		}
	}
	return registry.Chat{}, false, errs
}

// stored is the end of session as its transcript in home tells it;
// transcript.ErrNotFound when home holds none, or it is a sub-agent's.
func stored(name, home, session string) (registry.Event, error) {
	e := registry.Event{Kind: registry.End, Engine: name, SessionID: session, Home: home, Source: "stored", Read: true}
	r, err := transcript.For(name)
	if err != nil {
		return e, err
	}
	if e.TranscriptPath, err = r.Locate(home, session); err != nil {
		return e, err
	}
	sub := false
	switch name {
	case "codex":
		m, err := transcript.ReadCodexMeta(e.TranscriptPath)
		if err != nil {
			return e, err
		}
		sub = m.SubAgent
	case "opencode":
		s, err := transcript.FindOpenCodeSession(home, session, "", time.Time{})
		if err != nil {
			return e, err
		}
		sub, e.Directory = s.Parent != "", s.Directory
		e.Name, e.NameSource = engine.OpenCodeTitle(s.Title)
	case "omp": // Locate finds no sub-agent's session: those lie a folder deeper
		m, err := transcript.ReadOMPMeta(e.TranscriptPath)
		if err != nil {
			return e, err
		}
		e.Directory = m.Directory
		e.Name, e.NameSource = engine.OMPTitle(m.Title, m.Renamed)
	}
	if sub {
		return e, fmt.Errorf("%w: %s is a sub-agent's session", transcript.ErrNotFound, session)
	}
	f, err := r.Facts(registry.Chat{Engine: name, SessionID: session, Home: home, TranscriptPath: e.TranscriptPath})
	if err != nil {
		return e, err
	}
	e.Model, e.Effort = f.Model, f.Effort
	if f.Directory != "" {
		e.Directory = f.Directory
	}
	if name == "omp" {
		e.Directory = engine.OMPDirectory(e.Directory)
	}
	e.Said = registry.Said{Prompt: f.Prompt, PromptAt: f.PromptAt, Answer: f.Answer, AnswerAt: f.AnswerAt}
	if said := max(f.PromptAt, f.AnswerAt); said > 0 {
		e.At = time.UnixMilli(said)
	} else if info, err := os.Stat(e.TranscriptPath); err == nil {
		e.At = info.ModTime()
	}
	return e, nil
}

// pinHome makes c resume in its own home, whichever process opens it.
func pinHome(ctx context.Context, reg *registry.Registry, c registry.Chat) (registry.Chat, error) {
	eng, err := engine.For(c.Engine)
	if err != nil {
		return c, err
	}
	hv, ok := eng.(engine.HomeVar)
	if !ok {
		return c, nil
	}
	raw := launch.Spec{Env: map[string]string{hv.HomeVar(): c.Home}}.Encode()
	return reg.Set(ctx, c.ChatID, registry.Patch{Launch: &raw})
}
