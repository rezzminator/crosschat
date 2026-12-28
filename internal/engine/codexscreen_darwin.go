package engine

import "syscall"

// codexScreenAttr is none: macOS ends no child with its parent.
func codexScreenAttr() *syscall.SysProcAttr { return nil }

// codexServerAttr keeps the terminal's Ctrl-C from a screen's server.
// shortcut: macOS ends no child with its parent, so a wrapper killed by SIGKILL
// leaves its server until the next codex-screen start reaps it; watch the parent
// when that shows.
func codexServerAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
