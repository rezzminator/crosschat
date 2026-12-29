// Package address turns the text a person or model types into exactly one
// chat, and a chat into the shortest text that names it.
//
//   - Resolve: self, a terminal, name#hex, then an engine session id, then a chat id prefix, then a name.
//   - WithSelf: who "self" and "me" are.
//   - Of: the shortest unique address of a chat.
//   - ErrNotFound, ErrAmbiguous: the two failures that are not registry errors.
package address

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/registry"
)

// MinIDPrefix is the shortest chat id prefix a bare address may be.
const MinIDPrefix = 8

// minHashPrefix is the shortest hex part of a name#hex address.
const minHashPrefix = 4

// ErrNotFound: nothing matched the address.
type ErrNotFound struct{ Address string }

func (e *ErrNotFound) Error() string { return fmt.Sprintf("no chat matches %q", e.Address) }

// Candidate is one of several chats an address matched.
type Candidate struct {
	Address string `json:"address"`
	State   string `json:"state"`
	Engine  string `json:"engine"`
}

// ErrAmbiguous: more than one chat matched; each candidate carries its unique
// address.
type ErrAmbiguous struct {
	Address    string
	Candidates []Candidate
}

func (e *ErrAmbiguous) Error() string {
	parts := make([]string, len(e.Candidates))
	for i, c := range e.Candidates {
		parts[i] = fmt.Sprintf("%s (%s, %s)", c.Address, c.Engine, c.State)
	}
	return fmt.Sprintf("%q matches %d chats: %s", e.Address, len(e.Candidates), strings.Join(parts, ", "))
}

// Resolve finds the one chat text names, after reaping chats whose host is
// gone and bringing in those no hook reported. "self" and "me" are the calling
// chat. Else the first rule that matches anything wins: the exact terminal a
// running chat shows in; name#hex; an exact engine session id anywhere in a
// chat's chain; a chat id prefix of 8 or more characters; a name, among
// running chats first, else the name ls shows for a running chat nobody
// named, else among ended ones; the whole id of a session an
// engine's store holds and no chat has.
func Resolve(ctx context.Context, reg *registry.Registry, text string) (registry.Chat, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return registry.Chat{}, &ErrNotFound{Address: text}
	}
	if err := reg.Reap(ctx); err != nil {
		return registry.Chat{}, err
	}
	if IsSelf(text) {
		return self(ctx, reg, text)
	}
	unnamed, scanErr := adopt.Scan(ctx, reg)
	for _, rule := range []func(context.Context, *registry.Registry, string) ([]registry.Chat, error){byTerminal, byNameHash, bySession, byIDPrefix, byName} {
		matched, err := rule(ctx, reg, text)
		if err != nil {
			return registry.Chat{}, err
		}
		switch len(matched) {
		case 0:
			continue
		case 1:
			return matched[0], nil
		default:
			return registry.Chat{}, ambiguous(ctx, reg, text, matched)
		}
	}
	if scanErr != nil { // the chat may be one that could not be read
		return registry.Chat{}, fmt.Errorf("no recorded chat matches %q, and the running ones could not all be read: %w", text, scanErr)
	}
	c, found, err := adopt.Stored(ctx, reg, text)
	if err != nil {
		return registry.Chat{}, err
	}
	if !found {
		return registry.Chat{}, &ErrNotFound{Address: text}
	}
	if len(unnamed) > 0 {
		// Recorded as ended; one of these processes may still run it, and a
		// second one resuming it would write into the same session.
		jsonlog.Error("address", "a stored session may be running", "session", text, "unnamed", errors.Join(unnamed...).Error())
	}
	return c, nil
}

type selfKey struct{}

// WithSelf makes "self" and "me" name the chat who finds, asked only when an
// address says so.
func WithSelf(ctx context.Context, who func(context.Context, *registry.Registry) (*registry.Chat, error)) context.Context {
	return context.WithValue(ctx, selfKey{}, who)
}

// IsSelf reports whether text names the calling chat.
func IsSelf(text string) bool {
	return strings.EqualFold(text, "self") || strings.EqualFold(text, "me")
}

func self(ctx context.Context, reg *registry.Registry, text string) (registry.Chat, error) {
	who, ok := ctx.Value(selfKey{}).(func(context.Context, *registry.Registry) (*registry.Chat, error))
	if !ok {
		return registry.Chat{}, &ErrNotFound{Address: text}
	}
	c, err := who(ctx, reg)
	if err != nil {
		return registry.Chat{}, fmt.Errorf("%q is the calling chat: %w", text, err)
	}
	if c == nil {
		return registry.Chat{}, &ErrNotFound{Address: text}
	}
	return *c, nil
}

func byTerminal(ctx context.Context, reg *registry.Registry, text string) ([]registry.Chat, error) {
	if !strings.Contains(text, ":/") { // "{terminal}:{socket path}:{pane}"
		return nil, nil
	}
	running, err := reg.Running(ctx)
	if err != nil {
		return nil, err
	}
	var out []registry.Chat
	for _, c := range running {
		if c.Terminal == text {
			out = append(out, c)
		}
	}
	return out, nil
}

func ambiguous(ctx context.Context, reg *registry.Registry, text string, chats []registry.Chat) error {
	out := &ErrAmbiguous{Address: text}
	for _, c := range chats {
		addr, err := Of(ctx, reg, c)
		if err != nil {
			return err
		}
		out.Candidates = append(out.Candidates, Candidate{Address: addr, State: c.State, Engine: c.Engine})
	}
	return out
}

func isHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r == '-') {
			return false
		}
	}
	return s != ""
}

func byNameHash(ctx context.Context, reg *registry.Registry, text string) ([]registry.Chat, error) {
	at := strings.LastIndexByte(text, '#')
	if at <= 0 {
		return nil, nil
	}
	name, hex := text[:at], strings.ToLower(text[at+1:])
	if !isHex(hex) {
		return nil, nil
	}
	chats, err := reg.ByName(ctx, name)
	if err != nil {
		return nil, err
	}
	var out []registry.Chat
	for _, c := range chats {
		if strings.HasPrefix(c.ChatID, hex) {
			out = append(out, c)
		}
	}
	return out, nil
}

func bySession(ctx context.Context, reg *registry.Registry, text string) ([]registry.Chat, error) {
	return reg.ByAnySession(ctx, text)
}

func byIDPrefix(ctx context.Context, reg *registry.Registry, text string) ([]registry.Chat, error) {
	prefix := strings.ToLower(text)
	if len(prefix) < MinIDPrefix || !isHex(prefix) {
		return nil, nil
	}
	return reg.ByIDPrefix(ctx, prefix)
}

func byName(ctx context.Context, reg *registry.Registry, text string) ([]registry.Chat, error) {
	chats, err := reg.ByName(ctx, text)
	if err != nil {
		return nil, err
	}
	running, ended := split(chats)
	if len(running) > 0 {
		return running, nil
	}
	shown, err := shownAs(ctx, reg, text)
	if err != nil || len(shown) > 0 {
		return shown, err
	}
	return ended, nil
}

// shownAs are the running chats nobody named that ls shows by text.
func shownAs(ctx context.Context, reg *registry.Registry, text string) ([]registry.Chat, error) {
	running, err := reg.Running(ctx)
	if err != nil {
		return nil, err
	}
	var out []registry.Chat
	for _, c := range running {
		if c.Name == "" && c.DisplayName() == text {
			out = append(out, c)
		}
	}
	return out, nil
}

func split(chats []registry.Chat) (running, ended []registry.Chat) {
	for _, c := range chats {
		if c.Running() {
			running = append(running, c)
		} else {
			ended = append(ended, c)
		}
	}
	return running, ended
}

// Of is the shortest text Resolve maps back to c: its name when the name
// alone resolves to it, else name#hex with the shortest unique chat id prefix
// of at least 4 characters. A chat with no stored name is addressed by the
// shortest unique prefix of its chat id, at least 8 characters.
func Of(ctx context.Context, reg *registry.Registry, c registry.Chat) (string, error) {
	if c.Name == "" {
		return idPrefix(ctx, reg, c)
	}
	same, err := reg.Namesakes(ctx, c.Name)
	if err != nil {
		return "", err
	}
	running, ended := split(same)
	pool := running
	if !c.Running() {
		shown, err := shownAs(ctx, reg, c.Name)
		if err != nil {
			return "", err
		}
		pool = ended
		if len(running) > 0 || len(shown) > 0 {
			pool = nil // a bare name reaches a running chat first
		}
	}
	if len(pool) == 1 && pool[0].ChatID == c.ChatID {
		shadowed, err := shadowed(ctx, reg, c)
		if err != nil {
			return "", err
		}
		if !shadowed {
			return c.Name, nil
		}
	}
	return c.Name + "#" + c.ChatID[:uniqueLength(c.ChatID, same, minHashPrefix)], nil
}

// shadowed reports whether Resolve would read c's name by a rule before the
// name rule (name#hex, an engine session id, a chat id prefix) and reach
// anything other than c alone.
func shadowed(ctx context.Context, reg *registry.Registry, c registry.Chat) (bool, error) {
	if IsSelf(c.Name) {
		return true, nil
	}
	for _, rule := range []func(context.Context, *registry.Registry, string) ([]registry.Chat, error){byNameHash, bySession, byIDPrefix} {
		matched, err := rule(ctx, reg, c.Name)
		if err != nil {
			return false, err
		}
		if len(matched) > 0 {
			return len(matched) != 1 || matched[0].ChatID != c.ChatID, nil
		}
	}
	return false, nil
}

func idPrefix(ctx context.Context, reg *registry.Registry, c registry.Chat) (string, error) {
	near, err := reg.ByIDPrefix(ctx, c.ChatID[:MinIDPrefix])
	if err != nil {
		return "", err
	}
	return c.ChatID[:uniqueLength(c.ChatID, near, MinIDPrefix)], nil
}

// uniqueLength is the shortest length, at least least, at which id's prefix
// starts no other chat id in others.
func uniqueLength(id string, others []registry.Chat, least int) int {
	n := least
	for _, o := range others {
		if o.ChatID == id {
			continue
		}
		common := 0
		for common < len(id) && common < len(o.ChatID) && id[common] == o.ChatID[common] {
			common++
		}
		n = max(n, common+1)
	}
	return min(n, len(id))
}
