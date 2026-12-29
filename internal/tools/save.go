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
		// Transcript is a file saved in place of a chat.
		Transcript string `json:"transcript"`
	}
	if err := decode("save", args, &a); err != nil {
		return Result{}, err
	}
	if a.File == "" {
		return Result{}, errors.New("save: file is required")
	}
	if a.Transcript != "" {
		if a.Chat != "" {
			return Result{}, errors.New("save: give chat or transcript, not both")
		}
		src, eng, err := transcript.OpenPath(a.Transcript)
		if err != nil {
			return Result{}, fmt.Errorf("save: %w", err)
		}
		head := fmt.Sprintf("# Transcript %s\n\n- engine: %s", a.Transcript, eng)
		return appendSave(a.File, head, a.Transcript, src, map[string]any{"transcript": a.Transcript})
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
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	head := fmt.Sprintf("# Chat %s\n\n- engine: %s\n- session: %s\n- folder: %s", addr, c.Engine, c.SessionID, dash(c.Directory))
	return appendSave(a.File, head, addr, src, map[string]any{"address": addr, "chat_id": c.ChatID})
}

// appendSave appends src under head to file; what names the source in the
// result, data carries its own facts.
func appendSave(file, head, what string, src transcript.Source, data map[string]any) (Result, error) {
	entries, _, err := src.Entries(0)
	if err != nil {
		return Result{}, fmt.Errorf("save: %w", err)
	}
	text := fmt.Sprintf("%s\n- saved: %s\n- entries: %d\n\n%s", head, time.Now().Format(time.RFC3339), len(entries), transcript.Render(entries))
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return Result{}, fmt.Errorf("save: %w", err)
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return Result{}, fmt.Errorf("save: write %s: %w", file, err)
	}
	if err := f.Close(); err != nil {
		return Result{}, fmt.Errorf("save: close %s: %w", file, err)
	}
	data["file"], data["entries"] = file, len(entries)
	return Result{Text: fmt.Sprintf("saved %d entries of %s to %s", len(entries), what, file), Data: data}, nil
}
