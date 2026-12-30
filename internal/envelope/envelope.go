// Package envelope is the one door for the text a delivered message carries:
// its body, a blank line, and a line naming the sender and how to reply.
//
//   - Text: one message's delivered text.
//   - Arrival: what a transcript row holds once a message arrived.
//   - Join: several messages drained at once.
//   - Messages: the joined text of claimed messages, senders read from the registry.
package envelope

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// Separator is the line between messages drained at once.
const Separator = "-----"

// Mark is in every delivered message that is not a command: what tells one
// typed into a chat from a person's own prompt.
const Mark = "— crosschat message from "

// Text is the delivered text of m; sender is nil when the sender is not a
// chat, and m.FromLabel is the address (or, for a shell, the user) the
// envelope names. A command of the receiver's engine is delivered bare: with
// anything after it, it would be another command. program is how the receiver
// runs crosschat in its shell (engine.CallCommand), "" when its model has the
// call tool.
func Text(m registry.Message, sender *registry.Chat, program string) string {
	if registry.IsCommand(m.Body) {
		return m.Body
	}
	if sender == nil {
		return fmt.Sprintf("%s\n\n%sa shell (%s); it has no reply address.", m.Body, Mark, m.FromLabel)
	}
	folder := filepath.Base(sender.Directory)
	if sender.Directory == "" {
		folder = "unknown folder"
	}
	reply := fmt.Sprintf("To answer, call the crosschat call tool with to %q.", m.FromLabel)
	if program != "" {
		reply = fmt.Sprintf(`To answer, run: %s call %s "your answer"`, program, terminal.ShellArg(m.FromLabel))
	}
	if m.AwaitsAnswer {
		reply = "The sender is waiting for this turn's answer: just answer, no tool call needed."
	}
	return fmt.Sprintf("%s\n\n%s%q (%s, %s). %s", m.Body, Mark, m.FromLabel, sender.Engine, folder, reply)
}

// Arrival is the part of a delivered text that does not hang on its sender:
// what a transcript row holds once the message arrived. The mark keeps a short
// body from matching a row that merely quotes its words.
func Arrival(body string) string {
	if registry.IsCommand(body) {
		return body
	}
	return body + "\n\n" + Mark
}

// Join joins delivered texts with a line of Separator between them.
func Join(texts []string) string {
	return strings.Join(texts, "\n"+Separator+"\n")
}

// Messages is the joined delivered text of msgs, each sender read from reg;
// program is Text's.
func Messages(ctx context.Context, reg *registry.Registry, msgs []registry.Message, program string) (string, error) {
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
		texts = append(texts, Text(m, sender, program))
	}
	return Join(texts), nil
}
