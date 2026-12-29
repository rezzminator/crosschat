package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// capture is `capture`: the chat's screen from its terminal.
func capture(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat string `json:"chat"`
		Tail int    `json:"tail"`
	}
	if err := decode("capture", args, &a); err != nil {
		return Result{}, err
	}
	if a.Tail < 0 {
		return Result{}, fmt.Errorf("capture: tail %d is negative", a.Tail)
	}
	return screenOf(ctx, reg, "capture", a.Chat, a.Tail)
}

func screenOf(ctx context.Context, reg *registry.Registry, tool, chat string, tail int) (Result, error) {
	if chat == "" {
		return Result{}, fmt.Errorf("%s: chat is required", tool)
	}
	c, err := address.Resolve(ctx, reg, chat)
	if err != nil {
		return Result{}, err
	}
	b, ref, err := paneOf(c)
	if err != nil {
		return Result{}, err
	}
	text, err := b.Capture(ctx, ref, tail)
	if err != nil {
		return Result{}, err
	}
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	return onScreen(c, addr, text, "screen", text), nil
}

// onScreen is the result of an act on c's terminal: which chat, at which
// address, on which terminal, and what key holds.
func onScreen(c registry.Chat, addr, text, key string, value any) Result {
	return Result{Text: text, Data: map[string]any{"chat_id": c.ChatID, "address": addr, "terminal": c.Terminal, key: value}}
}

// keys is `keys`: key names or literal text typed into the chat's terminal.
func keys(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat    string   `json:"chat"`
		Keys    []string `json:"keys"`
		Literal bool     `json:"literal"`
		Delay   int      `json:"delay"`
		Capture bool     `json:"capture"`
	}
	if err := decode("keys", args, &a); err != nil {
		return Result{}, err
	}
	if a.Chat == "" || len(a.Keys) == 0 {
		return Result{}, errors.New("keys: chat and at least one key are required")
	}
	if a.Delay < 0 {
		return Result{}, fmt.Errorf("keys: delay %d is negative", a.Delay)
	}
	c, err := address.Resolve(ctx, reg, a.Chat)
	if err != nil {
		return Result{}, err
	}
	b, ref, err := paneOf(c)
	if err != nil {
		return Result{}, err
	}
	// Read before the keys go: a failure after them would invite a second send.
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	if err := b.Keys(ctx, ref, a.Keys, a.Literal, time.Duration(a.Delay)*time.Millisecond); err != nil {
		return Result{}, err
	}
	if a.Capture {
		text, err := b.Capture(ctx, ref, terminal.Visible)
		if err != nil {
			return Result{}, fmt.Errorf("keys: sent %d key(s) to %s, but its screen could not be read; do not send them again: %w", len(a.Keys), c.ChatID, err)
		}
		return onScreen(c, addr, text, "screen", text), nil
	}
	return onScreen(c, addr, fmt.Sprintf("sent %d key(s) to %s", len(a.Keys), c.ChatID), "keys", len(a.Keys)), nil
}

// space is `space`: the chat's window placed in a named space ("" the
// default) and the name stored.
func space(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Name string `json:"name"`
		Chat string `json:"chat"`
	}
	if err := decode("space", args, &a); err != nil {
		return Result{}, err
	}
	c, err := chatOrCaller(ctx, reg, "space", a.Chat, caller)
	if err != nil {
		return Result{}, err
	}
	b, ref, err := paneOf(c)
	if err != nil {
		return Result{}, err
	}
	if err := b.Place(ctx, ref, a.Name); err != nil {
		return Result{}, err
	}
	if c, err = reg.Set(ctx, c.ChatID, registry.Patch{Space: &a.Name}); err != nil {
		return Result{}, err
	}
	where := "the default space"
	if a.Name != "" {
		where = "space " + a.Name
	}
	return Result{Text: fmt.Sprintf("moved %s to %s", c.ChatID, where), Data: map[string]any{"chat_id": c.ChatID, "space": a.Name}}, nil
}

type resolveData struct {
	ChatID    string `json:"chat_id"`
	Engine    string `json:"engine"`
	SessionID string `json:"session_id"`
	State     string `json:"state"`
	Hosting   string `json:"hosting"`
	Terminal  string `json:"terminal"`
	Name      string `json:"name"`
}

// resolve is `resolve`: the ids and state an address stands for, one
// tab-separated line.
func resolve(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	c, err := chatArgument(ctx, reg, "resolve", args)
	if err != nil {
		return Result{}, err
	}
	d := resolveData{c.ChatID, c.Engine, c.SessionID, c.State, c.Hosting, c.Terminal, c.DisplayName()}
	return Result{Text: strings.Join([]string{d.ChatID, d.Engine, d.SessionID, d.State, d.Hosting, dash(d.Terminal)}, "\t"), Data: d}, nil
}
