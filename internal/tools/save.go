package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// save appends a chat's transcript, rendered as text under a header, to a file.
func save(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		File string `json:"file"`
		Chat string `json:"chat"`
	}
	if err := decode("save", args, &a); err != nil {
		return Result{}, err
	}
	if a.File == "" {
		return Result{}, errors.New("save: file is required")
	}
	var c registry.Chat
	switch {
	case a.Chat != "":
		var err error
		if c, err = address.Resolve(ctx, reg, a.Chat); err != nil {
			return Result{}, err
		}
	case caller != nil:
		c = *caller
	default:
		return Result{}, errors.New("save: chat is required (a shell is not a chat)")
	}
	reader, err := transcript.For(c.Engine)
	if err != nil {
		return Result{}, err
	}
	src, err := reader.Open(c)
	if err != nil {
		return Result{}, fmt.Errorf("save: %w", err)
	}
	entries, _, err := src.Entries(0)
	if err != nil {
		return Result{}, fmt.Errorf("save: %w", err)
	}
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	text := fmt.Sprintf("# Chat %s\n\n- engine: %s\n- session: %s\n- folder: %s\n- saved: %s\n- entries: %d\n\n%s",
		addr, c.Engine, c.SessionID, dash(c.Directory), time.Now().Format(time.RFC3339), len(entries), transcript.Render(entries))
	f, err := os.OpenFile(a.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return Result{}, fmt.Errorf("save: %w", err)
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return Result{}, fmt.Errorf("save: write %s: %w", a.File, err)
	}
	if err := f.Close(); err != nil {
		return Result{}, fmt.Errorf("save: close %s: %w", a.File, err)
	}
	return Result{
		Text: fmt.Sprintf("saved %d entries of %s to %s", len(entries), addr, a.File),
		Data: map[string]any{"file": a.File, "address": addr, "chat_id": c.ChatID, "entries": len(entries)},
	}, nil
}
