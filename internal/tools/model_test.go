package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
)

// What message with answer brings back is what the turn that took the message said, or why it said nothing.
func TestWorkAnswerBringsTheAnswerBackToTheSender(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name  string
		after func(reg *registry.Registry, to registry.Chat) error
		want  string
	}{
		{"an answer", func(reg *registry.Registry, to registry.Chat) error {
			_, err := reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: "claude", SessionID: to.SessionID, Answer: "It is dry."})
			return err
		}, "Answer to your message “Is the pier dry?”:\n\nIt is dry."},
		{"the chat ends first", func(reg *registry.Registry, to registry.Chat) error {
			_, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: to.SessionID, Source: "exit"})
			return err
		}, "No answer to your message “Is the pier dry?”: "},
	} {
		reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
		if err != nil {
			t.Fatal(err)
		}
		var chats []registry.Chat
		for _, name := range []string{"alpha", "beta"} {
			c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s-" + name, Name: name, NameSource: "user"})
			if err != nil {
				t.Fatal(err)
			}
			chats = append(chats, c)
		}
		id, err := reg.Post(ctx, registry.Mail{To: chats[1], From: &chats[0], FromLabel: "alpha", Body: "Is the pier dry?", AwaitsAnswer: true})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- WorkAnswer(ctx, reg, id) }()
		if _, err := reg.Claim(ctx, chats[1].ChatID, registry.ByHook); err != nil {
			t.Fatal(err)
		}
		if err := reg.Delivered(ctx, id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if err := row.after(reg, chats[1]); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", row.name, err)
		}
		got, err := reg.Claim(ctx, chats[0].ChatID, registry.ByHook)
		if err != nil || len(got) != 1 || !strings.HasPrefix(got[0].Body, row.want) || got[0].FromLabel != "beta" || got[0].AwaitsAnswer {
			t.Errorf("%s: alpha got %+v, %v; want %q from beta", row.name, got, err, row.want)
		}
		reg.Close()
	}
}
