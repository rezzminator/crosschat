// Package testjail gives every test package its own HOME, state directory and
// engine homes, so no test reads the operator's database or engine files.
//
//   - Run: TestMain's body; jails the environment, then runs the tests.
//   - executable.go: WriteExecutable, a fake program written safely under fork.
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
		"BASH_ENV":                     "",
		"USER":                         "tester",
	} {
		if err := os.Setenv(name, value); err != nil {
			fmt.Fprintln(os.Stderr, "testjail:", name, err)
			return 1
		}
	}
	time.Local = time.UTC
	return m.Run()
}
