// Package envelope is the one door for the text a delivered message carries:
// its body, a blank line, and a line naming the sender and how to reply.
//
//   - Text: one message's delivered text.
//   - Join: several messages drained at once.
//   - Messages: the joined text of claimed messages, senders read from the registry.
package envelope

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rezzminator/crosschat/internal/registry"
)

// Separator is the line between messages drained at once.
const Separator = "-----"

// Text is the delivered text of m; sender is nil when the sender is not a
// chat, and m.FromLabel is the address (or, for a shell, the user) the
// envelope names. A command of the receiver's engine is delivered bare: with
// anything after it, it would be another command.
func Text(m registry.Message, sender *registry.Chat) string {
	if registry.IsCommand(m.Body) {
		return m.Body
	}
	if sender == nil {
		return fmt.Sprintf("%s\n\n— crosschat message from a shell (%s); it has no reply address.", m.Body, m.FromLabel)
	}
	folder := filepath.Base(sender.Directory)
	if sender.Directory == "" {
		folder = "unknown folder"
	}
	reply := fmt.Sprintf("To answer, call the crosschat call tool with to %q.", m.FromLabel)
	if m.AwaitsAnswer {
		reply = "The sender is waiting for this turn's answer: just answer, no tool call needed."
	}
	return fmt.Sprintf("%s\n\n— crosschat message from %q (%s, %s). %s", m.Body, m.FromLabel, sender.Engine, folder, reply)
}

// Join joins delivered texts with a line of Separator between them.
func Join(texts []string) string {
	return strings.Join(texts, "\n"+Separator+"\n")
}

// Messages is the joined delivered text of msgs, each sender read from reg.
func Messages(ctx context.Context, reg *registry.Registry, msgs []registry.Message) (string, error) {
	texts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		var sender *registry.Chat
		if m.FromChat != "" {
			c, err := reg.Get(ctx, m.FromChat)
			if err != nil {
				return "", fmt.Errorf("envelope of message %d: %w", m.ID, err)
			}
			sender = &c
		}
		texts = append(texts, Text(m, sender))
	}
	return Join(texts), nil
}
