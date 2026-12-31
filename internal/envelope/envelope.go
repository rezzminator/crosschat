// Package envelope is the one door for the text a delivered message carries:
// its body, a blank line, and a line naming the sender and how to reply.
//
//   - Text: one message's delivered text.
//   - Answer, NoAnswer: the body that brings an answer back to the chat that asked for it.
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
)

// Separator is the line between messages drained at once.
const Separator = "-----"

// Mark is in every delivered message that is not a command: what tells one
// typed into a chat from a person's own prompt.
const Mark = "— crosschat message from "

// Text is the delivered text of m; sender is nil when the sender is not a
// chat, and m.FromLabel is the address (or, for a shell, the user) the
// envelope names. A command of the receiver's engine is delivered bare: with
// anything after it, it would be another command.
func Text(m registry.Message, sender *registry.Chat) string {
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
	reply := fmt.Sprintf("To answer, use crosschat's message tool with to %q.", m.FromLabel)
	switch {
	case m.AwaitsAnswer:
		reply = "The sender is waiting for this turn's answer: just answer, no tool call needed."
	case strings.HasPrefix(m.Body, answerTo), strings.HasPrefix(m.Body, noAnswerTo):
		reply = "It expects no reply."
	}
	return fmt.Sprintf("%s\n\n%s%q (%s, %s). %s", m.Body, Mark, m.FromLabel, sender.Engine, folder, reply)
}

// The first words of a body that brings an answer back.
const (
	answerTo   = "Answer to your message "
	noAnswerTo = "No answer to your message "
)

// quotedOf is how much of the message an answer is to it repeats.
const quotedOf = 80

func quoted(sent string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(sent), "\n")
	if r := []rune(line); len(r) > quotedOf {
		line = string(r[:quotedOf]) + "…"
	}
	return "“" + line + "”"
}

// Answer is the body that brings answer back to the sender of sent.
func Answer(sent, answer string) string { return answerTo + quoted(sent) + ":\n\n" + answer }

// NoAnswer is the body that says why sent got none.
func NoAnswer(sent, why string) string { return noAnswerTo + quoted(sent) + ": " + why }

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
