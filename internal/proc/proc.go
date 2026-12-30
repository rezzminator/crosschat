// Package proc reads process facts with no exec: whether a process is alive
// with a recorded start time (against pid reuse), its start time, and its
// chain of ancestors.
//
//   - Alive, Start, Args, Ancestors, Forked, Process: this file.
//   - scan.go: List, every process of this user; Matching, those with the arguments asked for; Env, the environment one was started with.
//   - signal.go: Signal, the checked signal door; WaitGone.
//   - proc_darwin.go: the facts from sysctl (kern.proc.*, kern.procargs2); Dir (proc_info), TTY, WrittenFiles, StartedAt.
//   - proc_linux.go: the facts from /proc; Dir, TTY, WrittenFiles, StartedAt.
//   - proc_exe_darwin.go, proc_exe_linux.go: Executable, the path of the program a pid runs.
package proc

import (
	"errors"
	"slices"
	"time"
)

// Process is one process: its pid, start time and arguments.
type Process struct {
	PID   int
	Start string
	Args  []string
}

// ErrNoProcess is returned for a pid no process holds.
var ErrNoProcess = errors.New("no such process")

// Alive reports whether pid runs and, when start is recorded, started then.
// An unrecorded start (empty) is checked by existence alone. Only a pid no
// process holds is dead: a read that fails otherwise could not look, and a
// failure to look never ends a chat.
func Alive(pid int, start string) bool {
	if pid <= 0 {
		return false
	}
	now, err := Start(pid)
	if err != nil {
		return !errors.Is(err, ErrNoProcess)
	}
	return start == "" || now == start
}

// Args is the command line of the process pid that started at start, nil when
// that one is gone.
func Args(pid int, start string) []string {
	if !Alive(pid, start) {
		return nil
	}
	words := args(pid)
	if !Alive(pid, start) { // the pid was reused while it was read
		return nil
	}
	return words
}

// Start is the start time of pid, an opaque string equal across reads for one
// process and different for a later process reusing the pid.
func Start(pid int) (string, error) {
	info, err := read(pid)
	if err != nil {
		return "", err
	}
	return info.start, nil
}

// Ancestors lists pid's parent, its parent, and so on up to (not including)
// pid 1, nearest first. A parent whose facts cannot be read ends the chain.
func Ancestors(pid int) ([]Process, error) {
	info, err := read(pid)
	if err != nil {
		return nil, err
	}
	var chain []Process
	for parent := info.ppid; parent > 1 && len(chain) < 64; {
		up, err := read(parent)
		if err != nil {
			break
		}
		chain = append(chain, Process{PID: parent, Start: up.start, Args: args(parent)})
		parent = up.ppid
	}
	return chain, nil
}

// Forked reports whether p still shows its parent's arguments: a fork that has not run its own program yet (a
// shell's subshell, an engine about to run a tool), so no process of that program in its own right. A process
// that cannot be read is not reported as one.
func Forked(p Process) bool {
	info, err := read(p.PID)
	return err == nil && info.ppid > 1 && len(p.Args) > 0 && slices.Equal(args(info.ppid), p.Args)
}

// A process running its next program or on its way out answers wrongly for a
// moment: a read of it tries settleReads times, settleWait apart.
const (
	settleReads = 20
	settleWait  = 5 * time.Millisecond
)

type facts struct {
	ppid  int
	start string
}
