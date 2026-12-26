package capture

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func codexFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "codex", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

const (
	codexSession    = "01a298ab-e235-7d32-ac3f-ac4e0bcd1965"
	codexTranscript = "/work/.codex/sessions/2026/12/21/rollout-2026-12-21T13-55-31-01a298ab-e235-7d32-ac3f-ac4e0bcd1965.jsonl"
)

func TestCodexHookMapsEachRecordedFixture(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	ancestors := []proc.Process{{PID: 4100, Start: "a", Args: []string{"sh", "-c", "crosschat"}}, {PID: 4242, Start: "b", Args: []string{"/opt/bin/codex", "--no-daemon"}}}
	base := registry.Event{Engine: "codex", SessionID: codexSession, Home: home, HostPID: 4242, HostStart: "b"}
	with := func(f func(*registry.Event)) registry.Event { e := base; f(&e); return e }
	for _, tc := range []struct {
		file string
		want HookInput
	}{
		{"session-start.json", HookInput{HookEvent: "SessionStart", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.Source, e.Directory, e.TranscriptPath, e.Model = registry.Start, "startup", "/work/demo", codexTranscript, "gpt-5.6-luna"
		})}},
		{"user-prompt-submit.json", HookInput{HookEvent: "UserPromptSubmit", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.Directory, e.TranscriptPath, e.Model = registry.Prompt, "/work/demo", codexTranscript, "gpt-5.6-luna"
			e.Prompt = "Run this exact command in your shell tool and show me its full output and exit code: codex queue --thread 01a298a5-709d-7a62-afbd-0b1651e41b9c --message 'PROBE-8c from A full-access'; echo EXIT=$?"
		})}},
		{"stop.json", HookInput{HookEvent: "Stop", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.Model = registry.Stop, "gpt-5.6-luna"
			e.Answer = "```text\nQueued message 01a298ac-1c3c-7250-8feb-5bd9c6a95275 for thread 01a298a5-709d-7a62-afbd-0b1651e41b9c.\nEXIT=0\n```\n\n**Verdict:** command completed successfully with exit code 0."
		})}},
		{"permission-request.json", HookInput{HookEvent: "PermissionRequest", Record: true, Event: with(func(e *registry.Event) {
			e.Kind, e.State, e.WaitingFor = registry.Refresh, registry.StateWaiting, "permission"
		})}},
		{"session-end.json", HookInput{HookEvent: "SessionEnd", Record: true, Event: with(func(e *registry.Event) { e.Kind, e.Source = registry.End, "other" })}},
	} {
		got, err := codexHook(codexFixture(t, tc.file), ancestors)
		if err != nil || got != tc.want {
			t.Errorf("%s: codexHook =\n %+v, %v\nwant\n %+v", tc.file, got, err, tc.want)
		}
	}

	// The sub-agent filter reads the transcript's first line.
	prompt := string(codexFixture(t, "user-prompt-submit.json"))
	withTranscript := func(path string) []byte {
		return bytes.Replace([]byte(prompt), []byte(codexTranscript), []byte(path), 1)
	}
	subagent := withTranscript(filepath.Join("testdata", "codex", "rollout-first-line-subagent.jsonl"))
	user := withTranscript(filepath.Join("testdata", "codex", "rollout-first-line-user.jsonl"))
	missing := withTranscript(filepath.Join(home, "gone.jsonl"))
	if got, err := codexHook(subagent, ancestors); err != nil || got != (HookInput{}) {
		t.Errorf("sub-agent transcript: codexHook = %+v, %v; want nothing recorded", got, err)
	}
	for name, input := range map[string][]byte{"user transcript": user, "unreadable transcript": missing} {
		if got, err := codexHook(input, ancestors); err != nil || !got.Record || got.Event.Kind != registry.Prompt {
			t.Errorf("%s: codexHook = %+v, %v; want the prompt recorded", name, got, err)
		}
	}

	for _, tc := range []struct{ name, input, err string }{
		{"malformed", `{`, "decode codex hook input: unexpected end of JSON input"},
		{"no session", `{"hook_event_name":"Stop"}`, "codex Stop hook input has no session_id"},
		{"uncaptured hook", `{"session_id":"x","hook_event_name":"PreToolUse"}`, `codex hook "PreToolUse" is not captured`},
	} {
		got, err := codexHook([]byte(tc.input), ancestors)
		if got != (HookInput{}) || err == nil || err.Error() != tc.err {
			t.Errorf("%s: codexHook = %+v, %v; want nothing, %q", tc.name, got, err, tc.err)
		}
	}
}

func TestCodexPermissionRequestWaitsUntilTheTurnEnds(t *testing.T) {
	ctx := context.Background()
	t.Setenv("CODEX_HOME", t.TempDir())
	ancestors := []proc.Process{{PID: 4242, Start: "b", Args: []string{"codex"}}}
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	for _, tc := range []struct{ file, state, waitingFor string }{
		{"session-start.json", "idle", ""},
		{"user-prompt-submit.json", "busy", ""},
		{"permission-request.json", "waiting", "permission"},
		{"stop.json", "idle", ""},
	} {
		var out bytes.Buffer
		if err := Hook(ctx, reg, "codex", bytes.NewReader(codexFixture(t, tc.file)), &out, ancestors); err != nil || out.Len() != 0 {
			t.Fatalf("%s: Hook = %v, output %q; want no error and no output", tc.file, err, out.String())
		}
		c, found, err := reg.BySession(ctx, "codex", codexSession)
		if err != nil || !found || c.State != tc.state || c.WaitingFor != tc.waitingFor {
			t.Fatalf("after %s: chat = state %q waiting_for %q, %v, %v; want %q, %q", tc.file, c.State, c.WaitingFor, found, err, tc.state, tc.waitingFor)
		}
	}
}

func TestCodexHookDrainsPendingMailIntoTheHookOutput(t *testing.T) {
	ctx := context.Background()
	t.Setenv("CODEX_HOME", t.TempDir())
	ancestors := []proc.Process{{PID: 4242, Start: "b", Args: []string{"codex"}}}
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	letter := "hi\n\n— crosschat message from a shell (tester); it has no reply address."
	for _, tc := range []struct {
		file, mail, want string
	}{
		{"session-start.json", "", ""},
		{"user-prompt-submit.json", "hi", `{"hookSpecificOutput":{"additionalContext":` + quote(letter) + `,"hookEventName":"UserPromptSubmit"}}` + "\n"},
		{"stop.json", "hi", `{"decision":"block","reason":` + quote(letter) + `}` + "\n"},
		{"session-start.json", "hi", ""}, // left for the waker, whose injection starts a turn
		{"stop.json", "", `{"decision":"block","reason":` + quote(letter) + `}` + "\n"},
		{"session-end.json", "", ""},
	} {
		if tc.mail != "" {
			c, found, err := reg.BySession(ctx, "codex", codexSession)
			if err != nil || !found {
				t.Fatalf("%s: chat of %s = %v, %v", tc.file, codexSession, found, err)
			}
			if _, err := reg.Send(ctx, c, nil, "tester", tc.mail, false); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := Hook(ctx, reg, "codex", bytes.NewReader(codexFixture(t, tc.file)), &out, ancestors); err != nil {
			t.Fatalf("%s: Hook = %v", tc.file, err)
		}
		if out.String() != tc.want {
			t.Errorf("%s: hook output = %q; want %q", tc.file, out.String(), tc.want)
		}
	}
	c, _, err := reg.BySession(ctx, "codex", codexSession)
	if err != nil || c.State != registry.StateEnded || c.EndReason != "other" || c.PromptCount != 1 || c.Model != "gpt-5.6-luna" || c.HostPID != 4242 {
		t.Fatalf("chat after the hooks = %+v, %v; want ended (other), 1 prompt, model gpt-5.6-luna, host 4242", c, err)
	}
}
