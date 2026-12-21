package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func TestOpenCodeHomePrefersItsOwnVariableThenXDG(t *testing.T) {
	for _, tc := range []struct{ name, own, xdg, want string }{
		{"own", "/own", "/xdg", "/own"},
		{"xdg", "", "/xdg", "/xdg/opencode"},
		{"default", "", "", "/scratch/home/.config/opencode"},
	} {
		t.Setenv("OPENCODE_CONFIG_DIR", tc.own)
		t.Setenv("XDG_CONFIG_HOME", tc.xdg)
		t.Setenv("HOME", "/scratch/home")
		if got := (OpenCode{}).Home(); got != tc.want {
			t.Errorf("%s: Home = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestOpenCodeHostIsTheFirstAncestorWithItsStartTime(t *testing.T) {
	self := os.Getpid()
	want, err := proc.Start(self)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		in   []proc.Process
		want proc.Process
		err  string
	}{
		{"start carried", []proc.Process{{PID: 9, Start: "s"}, {PID: 8}}, proc.Process{PID: 9, Start: "s"}, ""},
		{"start read through proc", []proc.Process{{PID: self}}, proc.Process{PID: self, Start: want}, ""},
		{"no parent", nil, proc.Process{}, "opencode host: this process has no parent"},
	} {
		got, err := OpenCode{}.Host(tc.in, "")
		if got.PID != tc.want.PID || got.Start != tc.want.Start || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("%s: Host = %+v, %v; want %+v, %q", tc.name, got, err, tc.want, tc.err)
		}
	}
}

func TestOpenCodeRefreshChangesNothingAndWakeNamesThePlugin(t *testing.T) {
	ev, err := OpenCode{}.Refresh(context.Background(), registry.Chat{})
	if err != nil || ev != (registry.Event{}) {
		t.Errorf("Refresh = %+v, %v; want no change", ev, err)
	}
	err = OpenCode{}.Wake(context.Background(), registry.Chat{}, "x")
	if err == nil || !strings.Contains(err.Error(), "only the opencode plugin can inject") {
		t.Errorf("Wake error = %v; want one naming the plugin", err)
	}
}

func TestOpenCodeCallerResolvesTheSessionPassedWithCaller(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := proc.Process{PID: 777, Start: "t0"}
	for _, s := range []string{"ses_a", "ses_b"} {
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "opencode", SessionID: s, Source: "startup", HostPID: host.PID, HostStart: host.Start}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		meta map[string]any
		want string
		err  string
	}{
		{"first of two on one host", map[string]any{"session_id": "ses_a"}, "ses_a", ""},
		{"second of two on one host", map[string]any{"session_id": "ses_b"}, "ses_b", ""},
		{"unknown session", map[string]any{"session_id": "ses_zz"}, "", "opencode caller: no chat recorded for session ses_zz"},
		{"no session", map[string]any{}, "", "opencode caller: no session id (the plugin passes --caller)"},
	} {
		c, err := OpenCode{}.Caller(ctx, reg, host, tc.meta, nil)
		switch {
		case tc.err != "" && (err == nil || err.Error() != tc.err):
			t.Errorf("%s: Caller error = %v; want %q", tc.name, err, tc.err)
		case tc.err == "" && (err != nil || c.SessionID != tc.want):
			t.Errorf("%s: Caller = %+v, %v; want session %s", tc.name, c, err, tc.want)
		}
	}
}
