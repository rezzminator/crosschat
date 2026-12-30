package envelope

import (
	"context"
	"os"
	"path/filepath"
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
		via  string // how the receiver runs crosschat, "" for its tool
	}{
		{name: "a receiver with no tool", via: "crosschat", msgs: []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "alpha"}},
			want: "hi\n\n— crosschat message from \"alpha\" (codex, demo). To answer, run: crosschat call alpha \"your answer\""},
		{name: "an address the shell would take apart", via: "'/opt/a b/crosschat'", msgs: []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "it's $(me)#a1"}},
			want: "hi\n\n— crosschat message from \"it's $(me)#a1\" (codex, demo). To answer, run: '/opt/a b/crosschat' call 'it'\\''s $(me)#a1' \"your answer\""},
		{name: "a waiting sender and a receiver with no tool", via: "crosschat", msgs: []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "alpha", AwaitsAnswer: true}},
			want: "hi\n\n— crosschat message from \"alpha\" (codex, demo). The sender is waiting for this turn's answer: just answer, no tool call needed."},
		{"a chat sender", []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "alpha"}},
			"hi\n\n— crosschat message from \"alpha\" (codex, demo). To answer, call the crosschat call tool with to \"alpha\".", ""},
		{"a waiting sender", []registry.Message{{Body: "hi", FromChat: sender.ChatID, FromLabel: "alpha", AwaitsAnswer: true}},
			"hi\n\n— crosschat message from \"alpha\" (codex, demo). The sender is waiting for this turn's answer: just answer, no tool call needed.", ""},
		{"a shell", []registry.Message{{Body: "hi", FromLabel: "tester"}},
			"hi\n\n— crosschat message from a shell (tester); it has no reply address.", ""},
		{"two at once", []registry.Message{{Body: "one", FromLabel: "tester"}, {Body: "two", FromLabel: "tester"}},
			"one\n\n— crosschat message from a shell (tester); it has no reply address.\n-----\ntwo\n\n— crosschat message from a shell (tester); it has no reply address.", ""},
	} {
		got, err := Messages(ctx, reg, row.msgs, row.via)
		if err != nil || got != row.want {
			t.Errorf("%s:\n got %q, %v\nwant %q", row.name, got, err, row.want)
		}
	}
	if _, err := Messages(ctx, reg, []registry.Message{{ID: 9, Body: "x", FromChat: "gone"}}, ""); err == nil || err.Error() != "envelope of message 9: chat gone: no such chat" {
		t.Fatalf("unknown sender error = %v", err)
	}
}
