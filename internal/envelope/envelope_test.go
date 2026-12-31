package envelope

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestMessagesNameTheSenderAndTheReply(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	sender, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s", Directory: "/work/demo", Name: "alpha", NameSource: "user"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name string
		msgs []registry.Message
		want string
	}{
		{"a chat sender", []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "alpha"}},
			"hi\n\n— crosschat message from \"alpha\" (codex, demo). To answer, use crosschat's message tool with to \"alpha\"."},
		{"a waiting sender", []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "alpha", AwaitsAnswer: true}},
			"hi\n\n— crosschat message from \"alpha\" (codex, demo). The sender is waiting for this turn's answer: just answer, no tool call needed."},
		{"an answer brought back", []registry.Message{{Body: Answer("Is the pier dry?\nLook twice.", "Yes."), FromChat: sender.ChatID, FromLabel: "alpha"}},
			"Answer to your message “Is the pier dry?”:\n\nYes.\n\n— crosschat message from \"alpha\" (codex, demo). It expects no reply."},
		{"no answer", []registry.Message{{Body: NoAnswer(strings.Repeat("é", 90), "the chat ended"), FromChat: sender.ChatID, FromLabel: "alpha"}},
			"No answer to your message “" + strings.Repeat("é", 80) + "…”: the chat ended\n\n— crosschat message from \"alpha\" (codex, demo). It expects no reply."},
		{"a shell", []registry.Message{{Body: "hi", FromLabel: "tester"}},
			"hi\n\n— crosschat message from a shell (tester); it has no reply address."},
		{"two at once", []registry.Message{{Body: "one", FromLabel: "tester"}, {Body: "two", FromLabel: "tester"}},
			"one\n\n— crosschat message from a shell (tester); it has no reply address.\n-----\ntwo\n\n— crosschat message from a shell (tester); it has no reply address."},
	} {
		got, err := Messages(ctx, reg, row.msgs)
		if err != nil || got != row.want {
			t.Errorf("%s:\n got %q, %v\nwant %q", row.name, got, err, row.want)
		}
	}
	if _, err := Messages(ctx, reg, []registry.Message{{ID: 9, Body: "x", FromChat: "gone"}}); err == nil || err.Error() != "envelope of message 9: chat gone: no such chat" {
		t.Fatalf("unknown sender error = %v", err)
	}
}
