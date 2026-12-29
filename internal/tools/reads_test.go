package tools

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
)

// ls reads the rows it lists: an ended chat it was not asked for is never scanned, though it shares a running
// chat's name, and `session` keeps the chats whose session id is one of those given.
func TestLsReadsOnlyTheChatsItLists(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crosschat.db")
	reg, err := registry.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	record := func(kind registry.Kind, session, name string, at int) {
		t.Helper()
		e := registry.Event{Kind: kind, Engine: "claude", SessionID: session, Name: name, NameSource: "user", At: t0.Add(time.Duration(at) * time.Minute)}
		if kind == registry.End {
			e.Source = "exit"
		}
		if _, err := reg.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	record(registry.Start, "s-run", "alpha", 0)
	for i, session := range []string{"s-old", "s-new", "s-hidden", "s-unread"} {
		name := "gone-" + session
		if session == "s-unread" {
			name = "alpha" // the running chat's address looks at its namesakes
		}
		record(registry.Start, session, name, i+1)
		record(registry.End, session, name, i+10)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, statement := range []string{
		"UPDATE chat SET killed_at = 1 WHERE session_id = 's-hidden'",
		"UPDATE chat SET runner_pid = 'unread' WHERE session_id = 's-unread'", // a full read of this row fails
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		args string
		want []string
	}{
		{`{}`, []string{"s-run"}},
		{`{"all":true,"uncapped":true,"session":["s-old","s-run","s-new","s-hidden","nobody"]}`, []string{"s-run", "s-new", "s-old"}},
		{`{"session":["s-old","s-run"]}`, []string{"s-run"}},
		{`{"session":["s-old"]}`, nil},
		{`{"killed":true,"session":["s-old","s-hidden"]}`, []string{"s-hidden"}},
		{`{"all":true,"session":["nobody"]}`, nil},
	} {
		got, err := run(t, reg, nil, "ls", tc.args)
		if err != nil {
			t.Errorf("ls %s: %v", tc.args, err)
			continue
		}
		data := got.Data.(map[string]any)
		var sessions []string
		for _, row := range data["chats"].([]lsRow) {
			sessions = append(sessions, row.SessionID)
		}
		if !slices.Equal(sessions, tc.want) || data["killed_count"] != 1 {
			t.Errorf("ls %s = %v with %v killed; want %v with 1", tc.args, sessions, data["killed_count"], tc.want)
		}
	}
}
