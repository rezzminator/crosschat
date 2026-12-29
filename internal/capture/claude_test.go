package capture

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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

// letter is body as a chat gets it from the shell of "tester".
func letter(body string) string {
	return body + "\n\n— crosschat message from a shell (tester); it has no reply address."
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
	for _, tc := range []struct {
		file, mail, want string
	}{
		{"session-start-startup.json", "", ""},
		{"stop-failure.json", "one", ""}, // Claude Code reads no answer of this hook: left for the waker
		{"stop.json", "", `{"decision":"block","reason":` + quote(letter("one")) + `}` + "\n"},
		{"stop-blocked.json", "two|three", ""}, // Claude Code can drop this answer: left for the waker
		{"user-prompt-submit.json", "", `{"hookSpecificOutput":{"additionalContext":` + quote(letter("two")+"\n-----\n"+letter("three")) + `,"hookEventName":"UserPromptSubmit"}}` + "\n"},
		{"stop.json", "four", `{"decision":"block","reason":` + quote(letter("four")) + `}` + "\n"},
		{"session-start-startup.json", "five", ""}, // left for the waker, whose injection starts a turn
		{"stop.json", "", `{"decision":"block","reason":` + quote(letter("five")) + `}` + "\n"},
	} {
		if tc.mail != "" {
			c, found, err := reg.BySession(ctx, "claude", sid)
			if err != nil || !found {
				t.Fatalf("%s: chat of %s = %v, %v", tc.file, sid, found, err)
			}
			for _, body := range strings.Split(tc.mail, "|") {
				if _, err := reg.Send(ctx, c, nil, "tester", body, false); err != nil {
					t.Fatal(err)
				}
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

const drainSession = "3b15550b-698d-4a07-af1f-fc06ff5cfe6c"

// drainStop runs the hook of a turn's end of drainSession, its output going to out.
func drainStop(t *testing.T, reg *registry.Registry, out io.Writer) error {
	t.Helper()
	claudeHome(t, 4242, `{"sessionId":"`+drainSession+`"}`)
	return Hook(context.Background(), reg, "claude", bytes.NewReader(fixture(t, "stop.json")), out, []proc.Process{{PID: 4242, Start: "b"}})
}

// waiting is a database whose chat drainSession holds bodies as its mail, and
// a connection to it beside the registry's.
func waiting(t *testing.T, bodies ...string) (*registry.Registry, *sql.DB, []int64) {
	t.Helper()
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	db, err := sql.Open("sqlite", reg.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: drainSession})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, body := range bodies {
		id, err := reg.Send(ctx, c, nil, "tester", body, false)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return reg, db, ids
}

// Mail whose hook output could not be written was never shown: all of it
// waits again, whatever the database refuses meanwhile.
func TestHookLeavesMailPendingWhenItsOutputCannotBeWritten(t *testing.T) {
	reg, db, ids := waiting(t, "one", "two", "three")
	if _, err := db.Exec("CREATE TRIGGER stuck BEFORE UPDATE OF delivered_at ON message WHEN OLD.body = 'two' AND OLD.delivered_at > 0 AND NEW.delivered_at = 0 BEGIN SELECT RAISE(FAIL, 'stuck'); END"); err != nil {
		t.Fatal(err)
	}
	if err := drainStop(t, reg, refusingWriter{}); err == nil || !strings.Contains(err.Error(), "broken pipe") {
		t.Fatalf("Hook = %v; want the write's error", err)
	}
	for _, id := range ids {
		m, err := reg.Message(context.Background(), id)
		if err != nil || m.DeliveredAt != 0 || m.ClaimedAt != 0 || !strings.Contains(m.FailedReason, "broken pipe") {
			t.Errorf("message %q: delivered %d, claimed %d, reason %q, %v; want pending, the write's error noted", m.Body, m.DeliveredAt, m.ClaimedAt, m.FailedReason, err)
		}
	}
}

// stoppingWriter takes the output as the hook is told to stop.
type stoppingWriter context.CancelFunc

func (w stoppingWriter) Write(p []byte) (int, error) {
	w()
	return len(p), nil
}

// Mail that went out is marked delivered, though the hook was told to stop.
func TestAHookToldToStopAsItWritesStillMarksItsMail(t *testing.T) {
	reg, _, ids := waiting(t, "hi")
	claudeHome(t, 4242, `{"sessionId":"`+drainSession+`"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := Hook(ctx, reg, "claude", bytes.NewReader(fixture(t, "stop.json")), stoppingWriter(cancel), []proc.Process{{PID: 4242, Start: "b"}})
	if err != nil {
		t.Fatalf("Hook = %v", err)
	}
	if m, err := reg.Message(context.Background(), ids[0]); err != nil || m.DeliveredAt == 0 {
		t.Errorf("message delivered %d, %v; want delivered", m.DeliveredAt, err)
	}
}

// stalledWriter is an engine that does not read its hook's output.
type stalledWriter chan struct{}

func (w stalledWriter) Write([]byte) (int, error) {
	<-w
	return 0, errors.New("closed")
}

// An engine that stops reading does not keep the database locked.
func TestHookGivesUpOnAnOutputNobodyReads(t *testing.T) {
	reg, _, ids := waiting(t, "hi")
	defer func(d time.Duration) { handLimit = d }(handLimit)
	handLimit = 20 * time.Millisecond
	stalled := make(stalledWriter)
	free := time.AfterFunc(10*time.Second, func() { close(stalled) })
	defer func() {
		if free.Stop() {
			close(stalled)
		}
	}()
	if err := drainStop(t, reg, stalled); err == nil || !strings.Contains(err.Error(), "not read within 20ms") {
		t.Fatalf("Hook = %v; want it to give up on the output", err)
	}
	if m, err := reg.Message(context.Background(), ids[0]); err != nil || m.DeliveredAt != 0 || m.ClaimedAt != 0 {
		t.Errorf("message delivered %d, claimed %d, %v; want pending", m.DeliveredAt, m.ClaimedAt, err)
	}
}

// A hook held up past its claim's lease finds its mail delivered by another:
// it neither shows it again nor takes that delivery back.
func TestHookLeavesMailAnotherDeliveredMeanwhile(t *testing.T) {
	for _, row := range []struct {
		name string
		out  io.Writer
	}{{"its output would be read", &bytes.Buffer{}}, {"its output cannot be written", refusingWriter{}}} {
		t.Run(row.name, func(t *testing.T) {
			reg, db, ids := waiting(t, "hi")
			if _, err := db.Exec("CREATE TRIGGER late AFTER UPDATE OF claimed_by ON message WHEN NEW.claimed_by = 'hook' BEGIN UPDATE message SET claimed_by = 'wake', claimed_at = NEW.claimed_at + 40000, delivered_at = 77 WHERE message_id = NEW.message_id; END"); err != nil {
				t.Fatal(err)
			}
			if err := drainStop(t, reg, row.out); err == nil {
				t.Error("Hook = nil; want the lost claim's error")
			}
			if b, ok := row.out.(*bytes.Buffer); ok && b.Len() != 0 {
				t.Errorf("hook output = %q; want none", b)
			}
			if m, err := reg.Message(context.Background(), ids[0]); err != nil || m.DeliveredAt != 77 || m.ClaimedBy != "wake" {
				t.Errorf("message delivered %d by %q, %v; want the other's delivery kept", m.DeliveredAt, m.ClaimedBy, err)
			}
		})
	}
}

// killingWriter is a hook killed, as by its engine's timeout, as it writes.
type killingWriter struct{}

func (killingWriter) Write([]byte) (int, error) {
	if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
		return 0, err
	}
	select {}
}

// The mail of a hook killed before its output is out goes to the next one.
func TestAHookKilledAsItWritesLosesNoMail(t *testing.T) {
	ctx := context.Background()
	const child = "CROSSCHAT_TEST_KILLED_HOOK"
	if path := os.Getenv(child); path != "" {
		reg, err := registry.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Fatal("the hook outlived its kill: ", drainStop(t, reg, killingWriter{}))
	}
	reg, db, ids := waiting(t, "hi")
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(limited, os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), child+"="+reg.Path())
	out, err := cmd.CombinedOutput()
	if exit := new(exec.ExitError); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || limited.Err() != nil {
		t.Fatalf("the hook's process = %v, %s; want it killed by its own write", err, out)
	}
	m, err := reg.Message(ctx, ids[0])
	if err != nil || m.ClaimedBy != "hook" || m.DeliveredAt != 0 {
		t.Fatalf("message after the kill: delivered %d, claimed by %q, %v; want claimed by the hook, not delivered", m.DeliveredAt, m.ClaimedBy, err)
	}
	if _, err := db.Exec("UPDATE message SET claimed_at = claimed_at - ?", registry.ClaimLease+1000); err != nil { // its lease runs out
		t.Fatal(err)
	}
	if err := reg.ReapHosts(ctx); err != nil {
		t.Fatal(err)
	}
	var next bytes.Buffer
	if err := drainStop(t, reg, &next); err != nil || next.String() != `{"decision":"block","reason":`+quote(letter("hi"))+"}\n" {
		t.Fatalf("the next hook's output = %q, %v; want the message", next.String(), err)
	}
}
