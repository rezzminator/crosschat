package engine

import "syscall"

// codexScreenAttr ends the screen with a wrapper that was killed.
func codexScreenAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}

// codexServerAttr keeps the terminal's Ctrl-C from a screen's server and ends
// it with a wrapper that was killed.
func codexServerAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
