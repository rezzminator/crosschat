package paths

import (
	"os"
	"testing"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestPathsFollowTheEnvironment(t *testing.T) {
	for _, row := range []struct {
		name                   string
		state, xdg, home, logs string
		db, log                string
	}{
		{name: "override", state: "/s", xdg: "/x", home: "/h", db: "/s/crosschat.db", log: "/s/logs"},
		{name: "xdg", xdg: "/x", home: "/h", db: "/x/crosschat/crosschat.db", log: "/x/crosschat/logs"},
		{name: "home", home: "/h", db: "/h/.local/state/crosschat/crosschat.db", log: "/h/.local/state/crosschat/logs"},
		{name: "plugin log dir", home: "/h", logs: "/l", db: "/h/.local/state/crosschat/crosschat.db", log: "/l/crosschat"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Setenv("CROSSCHAT_STATE", row.state)
			t.Setenv("XDG_STATE_HOME", row.xdg)
			t.Setenv("HOME", row.home)
			t.Setenv("PLUGIN_LOG_DIR", row.logs)
			db, err := Database()
			if err != nil || db != row.db {
				t.Fatalf("Database() = %q, %v; want %q", db, err, row.db)
			}
			log, err := LogDir()
			if err != nil || log != row.log {
				t.Fatalf("LogDir() = %q, %v; want %q", log, err, row.log)
			}
		})
	}
	t.Setenv("CROSSCHAT_STATE", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "")
	if dir, err := StateDir(); err == nil {
		t.Fatalf("StateDir() with no HOME = %q, nil; want an error", dir)
	}
}
