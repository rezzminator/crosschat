package capture

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "claude", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// claudeHome makes a Claude home holding the sessions file of pid.
func claudeHome(t *testing.T, pid int, body string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", strconv.Itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestClaudeHookMapsEachRecordedFixture(t *testing.T) {
	const sid, cleared = "3b15550b-698d-4a07-af1f-fc06ff5cfe6c", "e6b869be-75ca-4726-a5f9-2ccea9020f66"
	home := claudeHome(t, 4242, `{"sessionId":"`+sid+`","name":"auto-name","nameSource":"auto","messagingSocketPath":"/s.sock"}`)
	ancestors := []proc.Process{{PID: 4100, Start: "a", Args: []string{"/bin/sh", "-c", "crosschat hook claude"}}, {PID: 4242, Start: "b"}}
	base := registry.Event{Engine: "claude", Home: home, HostPID: 4242, HostStart: "b", Wake: "/s.sock"}
	with := func(f func(*registry.Event)) registry.Event { e := base; f(&e); return e }
	for _, tc := range []struct {
		file string
		want HookInput
	}{
		{"session-start-startup.json", HookInput{HookEvent: "SessionStart", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Source, e.Directory, e.Model, e.Name, e.NameSource = registry.Start, sid, "startup", "/work/demo", "claude-haiku-5-5", "auto-name", "auto"
			e.TranscriptPath = "/work/.claude/projects/-work-demo/" + sid + ".jsonl"
		})}},
		{"session-start-titled.json", HookInput{HookEvent: "SessionStart", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Source, e.Directory, e.Name, e.NameSource = registry.Start, cleared, "clear", "/work/demo", "probe-renamed", "user"
			e.TranscriptPath = "/work/.claude/projects/-work-demo/" + cleared + ".jsonl"
		})}},
		{"user-prompt-submit.json", HookInput{HookEvent: "UserPromptSubmit", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Prompt, e.Directory, e.Name, e.NameSource = registry.Prompt, sid, "PROBE-1: reply with the single word pong", "/work/demo", "auto-name", "auto"
			e.TranscriptPath = "/work/.claude/projects/-work-demo/" + sid + ".jsonl"
		})}},
		{"stop.json", HookInput{HookEvent: "Stop", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Answer, e.Model, e.Effort, e.Name, e.NameSource = registry.Stop, sid, "pong", "claude-haiku-5-5", "medium", "auto-name", "auto"
		})}},
		{"stop-blocked.json", HookInput{HookEvent: "Stop", Record: true, Unheard: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Answer, e.Model, e.Effort, e.Name, e.NameSource = registry.Stop, sid, "pong", "claude-haiku-5-5", "medium", "auto-name", "auto"
		})}},
		{"stop-failure.json", HookInput{HookEvent: "StopFailure", Record: true, Unheard: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Error, e.Model, e.Name, e.NameSource = registry.Stop, sid, "rate_limit", "claude-haiku-5-5", "auto-name", "auto"
		})}},
		// The sessions file names another session: its name is not this session's.
		{"session-end-exit.json", HookInput{HookEvent: "SessionEnd", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.SessionID, e.Source = registry.End, cleared, "prompt_input_exit"
		})}},
		{"session-end-clear.json", HookInput{}},
	} {
		got, err := claudeHook(fixture(t, tc.file), ancestors)
		if err != nil || got != tc.want {
			t.Errorf("%s: claudeHook =\n %+v, %v\nwant\n %+v", tc.file, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ name, input, err string }{
		{"sub-agent", `{"session_id":"x","hook_event_name":"Stop","agent_id":"a1"}`, ""},
		{"malformed", `{`, "decode claude hook input: unexpected end of JSON input"},
		{"no session", `{"hook_event_name":"Stop"}`, "claude Stop hook input has no session_id"},
		{"uncaptured hook", `{"session_id":"x","hook_event_name":"PreToolUse"}`, `claude hook "PreToolUse" is not captured`},
	} {
		got, err := claudeHook([]byte(tc.input), ancestors)
		if got != (HookInput{}) || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("%s: claudeHook = %+v, %v; want nothing, %q", tc.name, got, err, tc.err)
		}
	}
}

func TestHookDrainsPendingMailIntoTheHookOutput(t *testing.T) {
	ctx := context.Background()
	const sid = "3b15550b-698d-4a07-af1f-fc06ff5cfe6c"
	claudeHome(t, 4242, `{"sessionId":"`+sid+`"}`)
	ancestors := []proc.Process{{PID: 4242, Start: "b"}}
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	letter := "hi\n\n— crosschat message from a shell (tester); it has no reply address."
	for _, tc := range []struct {
		file, mail, want string
	}{
		{"session-start-startup.json", "", ""},
		{"stop-failure.json", "hi", ""}, // Claude Code reads no answer of this hook: left for the waker
		{"stop.json", "", `{"decision":"block","reason":` + quote(letter) + `}` + "\n"},
		{"stop-blocked.json", "hi", ""}, // Claude Code can drop this answer: left for the waker
		{"user-prompt-submit.json", "", `{"hookSpecificOutput":{"additionalContext":` + quote(letter) + `,"hookEventName":"UserPromptSubmit"}}` + "\n"},
		{"stop.json", "hi", `{"decision":"block","reason":` + quote(letter) + `}` + "\n"},
		{"session-start-startup.json", "hi", ""}, // left for the waker, whose injection starts a turn
		{"stop.json", "", `{"decision":"block","reason":` + quote(letter) + `}` + "\n"},
	} {
		if tc.mail != "" {
			c, found, err := reg.BySession(ctx, "claude", sid)
			if err != nil || !found {
				t.Fatalf("%s: chat of %s = %v, %v", tc.file, sid, found, err)
			}
			if _, err := reg.Send(ctx, c, nil, "tester", tc.mail, false); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := Hook(ctx, reg, "claude", bytes.NewReader(fixture(t, tc.file)), &out, ancestors); err != nil {
			t.Fatalf("%s: Hook = %v", tc.file, err)
		}
		if out.String() != tc.want {
			t.Errorf("%s: hook output = %q; want %q", tc.file, out.String(), tc.want)
		}
	}
	c, _, err := reg.BySession(ctx, "claude", sid)
	if err != nil || c.State != registry.StateIdle || c.LastAnswer != "pong" || c.PromptCount != 1 {
		t.Fatalf("chat after the hooks = %+v, %v; want idle, answer pong, 1 prompt", c, err)
	}
	if pending, err := reg.Claim(ctx, c.ChatID, registry.ByHook); err != nil || len(pending) != 0 {
		t.Fatalf("mail left after the drains = %+v, %v; want none", pending, err)
	}
	if err := Hook(ctx, reg, "pane", bytes.NewReader(nil), &bytes.Buffer{}, ancestors); err == nil || err.Error() != `hook: engine "pane" has no hook command` {
		t.Fatalf("Hook(pane) error = %v", err)
	}
}

func quote(s string) string {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func TestHookEventsCarryTheProcessChatAndTerminal(t *testing.T) {
	env := map[string]string{"CROSSCHAT_CHAT": "c1", "TMUX": "/tmp/tmux-1/default,99,0", "TMUX_PANE": "%3"}
	for _, row := range []struct {
		kind               registry.Kind
		wantChat, wantTerm string
	}{
		{registry.Start, "c1", "tmux:/tmp/tmux-1/default:%3"},
		{registry.Prompt, "c1", "tmux:/tmp/tmux-1/default:%3"},
		{registry.Stop, "", "tmux:/tmp/tmux-1/default:%3"},
		{registry.End, "", "tmux:/tmp/tmux-1/default:%3"},
	} {
		e := registry.Event{Kind: row.kind, HostPID: 7}
		fromProcess(context.Background(), &e, func(k string) string { return env[k] })
		if e.ChatID != row.wantChat || e.Terminal != row.wantTerm {
			t.Errorf("%s: chat %q terminal %q; want %q %q", row.kind, e.ChatID, e.Terminal, row.wantChat, row.wantTerm)
		}
	}
	shared := registry.Event{Kind: registry.Start}
	fromProcess(context.Background(), &shared, func(k string) string { return env[k] })
	if shared.ChatID != "" || shared.Terminal != "" {
		t.Errorf("under a shared server: chat %q terminal %q; want none", shared.ChatID, shared.Terminal)
	}
	e := registry.Event{Kind: registry.Start, HostPID: 7}
	fromProcess(context.Background(), &e, func(string) string { return "" })
	if e.ChatID != "" || e.Terminal != "" {
		t.Errorf("no environment: chat %q terminal %q; want none", e.ChatID, e.Terminal)
	}
}

type refusingWriter struct{}

func (refusingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// Mail whose hook output could not be written was never shown.
func TestHookLeavesMailPendingWhenItsOutputCannotBeWritten(t *testing.T) {
	ctx := context.Background()
	const sid = "3b15550b-698d-4a07-af1f-fc06ff5cfe6c"
	claudeHome(t, 4242, `{"sessionId":"`+sid+`"}`)
	ancestors := []proc.Process{{PID: 4242, Start: "b"}}
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, c, nil, "tester", "hi", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Hook(ctx, reg, "claude", bytes.NewReader(fixture(t, "stop.json")), refusingWriter{}, ancestors); err == nil {
		t.Fatal("Hook = nil; want the write's error")
	}
	m, err := reg.Message(ctx, id)
	if err != nil || m.DeliveredAt != 0 || m.ClaimedAt != 0 {
		t.Fatalf("message %+v, %v; want pending", m, err)
	}
}
