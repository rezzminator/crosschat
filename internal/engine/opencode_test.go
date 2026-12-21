package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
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

func TestOpenCodeCommandLines(t *testing.T) {
	pending := registry.Chat{ChatID: "c1", SessionID: "pending:c1", Name: "scout", Model: "p/m", Effort: "low", Directory: "/work"}
	running := registry.Chat{SessionID: "ses_a", Model: "p/m", Effort: "low"}
	spec := launch.Spec{Bin: "oc", Args: []string{"--x"}}
	type build func() ([]string, error)
	argv := func(f func() (terminalArgv []string, err error)) build { return f }
	for _, tc := range []struct {
		name string
		run  build
		want []string
	}{
		{"interactive pending", argv(func() ([]string, error) {
			c, err := OpenCode{}.Interactive(pending, spec, "go")
			return c.Argv, err
		}), []string{"oc", "-m", "p/m", "--prompt=go", "--x"}},
		{"interactive resume", argv(func() ([]string, error) {
			c, err := OpenCode{}.Interactive(running, spec, "")
			return c.Argv, err
		}), []string{"oc", "-m", "p/m", "-s", "ses_a", "--x"}},
		{"turn new session titled", argv(func() ([]string, error) {
			c, err := OpenCode{}.Turn(pending, spec, "-hi")
			return c.Argv, err
		}), []string{"oc", "run", "--format", "json", "-m", "p/m", "--variant", "low", "--title", "scout", "--dir", "/work", "--x", "--", "-hi"}},
		{"turn resume", argv(func() ([]string, error) {
			c, err := OpenCode{}.Turn(running, spec, "hi")
			return c.Argv, err
		}), []string{"oc", "run", "--format", "json", "-m", "p/m", "--variant", "low", "-s", "ses_a", "--x", "--", "hi"}},
		{"fork screen", argv(func() ([]string, error) {
			c, err := OpenCode{}.Fork(running, registry.Chat{SessionID: "pending:c2", Model: "p/m"}, spec, false, "go")
			return c.Argv, err
		}), []string{"oc", "-m", "p/m", "-s", "ses_a", "--fork", "--prompt=go", "--x"}},
		{"fork headless", argv(func() ([]string, error) {
			c, err := OpenCode{}.Fork(running, registry.Chat{SessionID: "pending:c2", Name: "twin"}, spec, true, "go")
			return c.Argv, err
		}), []string{"oc", "run", "--format", "json", "--title", "twin", "-s", "ses_a", "--fork", "--x", "--", "go"}},
	} {
		got, err := tc.run()
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: argv = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"fork of a pending chat", func() error { _, err := OpenCode{}.Fork(pending, running, spec, false, ""); return err }(), "opencode cannot fork c1: it has no session yet"},
		{"headless fork without prompt", func() error { _, err := OpenCode{}.Fork(running, pending, spec, true, ""); return err }(), "opencode fork: a headless fork needs a prompt"},
		{"turn without text", func() error { _, err := OpenCode{}.Turn(running, spec, ""); return err }(), "opencode turn: no text"},
	} {
		if tc.err == nil || tc.err.Error() != tc.want {
			t.Errorf("%s: error = %v; want %q", tc.name, tc.err, tc.want)
		}
	}
}

func TestOpenCodeTurnResultReadsTheJSONLines(t *testing.T) {
	const out = `{"type":"step_start","sessionID":"ses_n","part":{"messageID":"m1"}}
not json
{"type":"text","sessionID":"ses_n","part":{"messageID":"m1","text":"first"}}
{"type":"text","sessionID":"ses_n","part":{"messageID":"m2","text":"hel"}}
{"type":"text","sessionID":"ses_n","part":{"messageID":"m2","text":"lo"}}
{"type":"error","sessionID":"ses_n","error":{"name":"APIError","data":{"message":"rate limited"}}}
`
	sid, answer, turnErr, err := OpenCode{}.TurnResult([]byte(out))
	if sid != "ses_n" || answer != "hello" || turnErr != "rate limited" || err != nil {
		t.Errorf("TurnResult = %q, %q, %q, %v; want ses_n, hello, rate limited, nil", sid, answer, turnErr, err)
	}
	if _, _, _, err := (OpenCode{}).TurnResult([]byte("banner only\n")); err == nil || err.Error() != "opencode turn result: no JSON event in the output" {
		t.Errorf("TurnResult of no events = %v; want the no-event error", err)
	}
}

func TestOpenCodeRetuneAcceptsProviderModelOnly(t *testing.T) {
	for _, tc := range []struct {
		model, effort string
		err           bool
	}{{"p/m", "low", false}, {"", "high", false}, {"opus", "", true}} {
		err := OpenCode{}.Retune(context.Background(), registry.Chat{}, tc.model, tc.effort)
		var nr *ErrNoRoute
		if errors.As(err, &nr) != tc.err {
			t.Errorf("Retune(%q, %q) = %v; want no-route %v", tc.model, tc.effort, err, tc.err)
		}
	}
}

func TestOpenCodeSharedHostIsTrueOnlyWithAnotherRunningChat(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := proc.Process{PID: 777, Start: "t0"}
	var chats []registry.Chat
	for _, s := range []string{"ses_a", "ses_b"} {
		c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "opencode", SessionID: s, Source: "startup", HostPID: host.PID, HostStart: host.Start})
		if err != nil {
			t.Fatal(err)
		}
		chats = append(chats, c)
	}
	shared := func(c registry.Chat) bool {
		got, err := OpenCode{}.SharedHost(ctx, reg, c)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if !shared(chats[0]) {
		t.Errorf("SharedHost with two running chats = false; want true")
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "opencode", SessionID: "ses_b", Source: "x"}); err != nil {
		t.Fatal(err)
	}
	if shared(chats[0]) {
		t.Errorf("SharedHost after the other chat ended = true; want false")
	}
}

func TestOpenCodeOpsOfAChatOffScreenHaveNoRoute(t *testing.T) {
	ops := map[string]func(context.Context, registry.Chat) error{
		"interrupt": OpenCode{}.Interrupt,
		"rename":    func(ctx context.Context, c registry.Chat) error { return OpenCode{}.Rename(ctx, c, "plan") },
		"select":    OpenCode{}.Select,
	}
	chats := map[string]registry.Chat{
		"headless": {ChatID: "c1", SessionID: "ses_a", State: registry.StateIdle, Hosting: registry.HostingHeadless},
		"ended":    {ChatID: "c2", SessionID: "ses_b", State: registry.StateEnded, Hosting: registry.HostingPane},
	}
	for op, run := range ops {
		for what, c := range chats {
			// an op that reached the plugin would wait for its answer past this deadline
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := run(ctx, c)
			cancel()
			var nr *ErrNoRoute
			if !errors.As(err, &nr) || nr.What != op {
				t.Errorf("%s of a %s chat = %v; want no route for %s", op, what, err, op)
			}
		}
	}
}
