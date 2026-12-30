// Package testjail gives every test package its own HOME, state directory and
// engine homes, so no test reads the operator's database or engine files.
//
//   - Run: TestMain's body; jails the environment, then runs the tests.
//   - executable.go: WriteExecutable, a fake program written safely under fork.
//   - unrestricted.go: Unrestricted, a program whose environment a test may read on macOS too; testdata holds its sources.
//   - hosttable.go: HostTable, the process table held by one test at a time.
package testjail

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Run jails the process environment and runs m.
func Run(m *testing.M) int {
	root, err := os.MkdirTemp("", "crosschat-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testjail:", err)
		return 1
	}
	defer os.RemoveAll(root)
	for name, value := range map[string]string{
		"HOME":                         root,
		"XDG_CONFIG_HOME":              filepath.Join(root, ".config"),
		"XDG_STATE_HOME":               filepath.Join(root, ".local", "state"),
		"XDG_CACHE_HOME":               filepath.Join(root, ".cache"),
		"CROSSCHAT_STATE":              "",
		"PLUGIN_LOG_DIR":               "",
		"CLAUDE_CONFIG_DIR":            "",
		"CLAUDE_CODE_MESSAGING_SOCKET": "",
		"CODEX_HOME":                   "",
		"OPENCODE_CONFIG_DIR":          "",
		"PI_CODING_AGENT_DIR":          "",
		"PI_CONFIG_DIR":                "",
		"PI_PROFILE":                   "",
		"OMP_PROFILE":                  "",
		"PI_SESSION_ID":                "",
		"PI_SESSION_FILE":              "",
		"BASH_ENV":                     "",
		"ZDOTDIR":                      "",
		"USER":                         "tester",
		"CROSSCHAT_WORKER_BIN":         "/usr/bin/true", // a worker never re-runs the test binary
		"CROSSCHAT_CHAT":               "",
		"CROSSCHAT_NAME":               "",
		"CROSSCHAT_ENV":                "",
		"CROSSCHAT_SESSION":            "",
		"CROSSCHAT_OFF":                "",
		"CODEX_THREAD_ID":              "",
		"TMUX":                         "",
		"TMUX_PANE":                    "",
		"HERDR_ENV":                    "",
		"HERDR_PANE_ID":                "",
		"HERDR_TAB_ID":                 "",
		"HERDR_WORKSPACE_ID":           "",
		"HERDR_SOCKET_PATH":            "",
		"HERDR_BIN_PATH":               "",
		"HERDR_SESSION":                "",
		"HERDR_CONFIG_PATH":            "",
		"PATH":                         filepath.Join(root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
	} {
		if err := os.Setenv(name, value); err != nil {
			fmt.Fprintln(os.Stderr, "testjail:", name, err)
			return 1
		}
	}
	// A test that reaches an engine binary by its bare name fails loudly
	// instead of starting a real session.
	built.dir = filepath.Join(root, "built")
	for _, dir := range []string{filepath.Join(root, "bin"), built.dir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "testjail:", err)
			return 1
		}
	}
	for _, eng := range []string{"claude"} { // the doctor reads codex on PATH as installed
		if err := WriteExecutable(filepath.Join(root, "bin", eng), []byte("#!/bin/sh\necho \"testjail: a test ran the real "+eng+" binary\" >&2\nexit 97\n"), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "testjail:", err)
			return 1
		}
	}
	time.Local = time.UTC
	return m.Run()
}
