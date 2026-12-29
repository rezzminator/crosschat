package oneshot

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// fake puts a program called name first on PATH; it records its arguments,
// CROSSCHAT_OFF and stdin in dir, then prints output.
func fake(t *testing.T, name, output string, exit int) string {
	t.Helper()
	bin, out := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\nprintf '%s' \"$*\" > '" + out + "/args'\nprintf '%s' \"$CROSSCHAT_OFF\" > '" + out + "/off'\ncat > '" + out + "/stdin'\ncat <<'EOT'\n" + output + "\nEOT\nexit " + string(rune('0'+exit)) + "\n"
	if err := testjail.WriteExecutable(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return out
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunCallsTheEngineWithoutRegisteringAChat(t *testing.T) {
	codex := `{"type":"thread.started"}
{"type":"item.completed","item":{"type":"agent_message","text":"first"}}
{"type":"item.completed","item":{"type":"agent_message","text":"second"}}`
	for _, tc := range []struct {
		name, engine, model, output, wantArgs, wantAnswer string
	}{
		{"claude", "claude", "haiku", `{"result":"fine"}`, "-p --no-session-persistence --output-format json --model haiku", "fine"},
		{"claude default model", "claude", "", `{"result":"fine"}`, "-p --no-session-persistence --output-format json", "fine"},
		{"codex", "codex", "gpt-x", codex, "exec --ephemeral --json --skip-git-repo-check -m gpt-x", "second"},
	} {
		out := fake(t, tc.engine, tc.output, 0)
		got, err := Run(context.Background(), tc.engine, tc.model, "the question")
		if err != nil || got != tc.wantAnswer {
			t.Errorf("%s: Run = %q, %v; want %q", tc.name, got, err, tc.wantAnswer)
		}
		for file, want := range map[string]string{"args": tc.wantArgs, "off": "1", "stdin": "the question"} {
			if g := read(t, out, file); g != want {
				t.Errorf("%s: %s = %q; want %q (in %s)", tc.name, file, g, want, out)
			}
		}
	}
}

func TestRunFailures(t *testing.T) {
	for _, tc := range []struct {
		name, engine, prompt, output string
		exit                         int
		err                          string
	}{
		{"unknown engine", "opencode", "q", "", 0, `oneshot: engine "opencode" is not claude or codex`},
		{"empty prompt", "claude", "  ", "", 0, "oneshot: the prompt is empty"},
		{"engine fails", "claude", "q", "it broke", 3, "oneshot: claude: exit status 3: it broke"},
		{"claude error result", "claude", "q", `{"result":"rate limited","is_error":true}`, 0, "oneshot: claude: the call ended in an error: rate limited"},
		{"claude not json", "claude", "q", "hello", 0, "oneshot: claude: result is not JSON: invalid character 'h' looking for beginning of value"},
		{"codex no message", "codex", "q", `{"type":"thread.started"}`, 0, "oneshot: codex: no agent_message in its output"},
		{"codex error", "codex", "q", `{"type":"error","message":"no quota"}`, 0, "oneshot: codex: the call ended in an error: no quota"},
	} {
		if tc.output != "" || tc.exit != 0 {
			fake(t, tc.engine, tc.output, tc.exit)
		}
		got, err := Run(context.Background(), tc.engine, "", tc.prompt)
		if got != "" || err == nil || err.Error() != tc.err {
			t.Errorf("%s: Run = %q, %v; want error %q", tc.name, got, err, tc.err)
		}
	}
}
