package proc

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// List is every process of this user. A process that ends while it is read
// is left out; a process table that cannot be read is an error.
func List() ([]Process, error) {
	pids, err := own()
	if err != nil {
		return nil, fmt.Errorf("list the processes of user %d: %w", os.Getuid(), err)
	}
	out := make([]Process, 0, len(pids))
	for _, pid := range pids {
		start, err := Start(pid)
		if errors.Is(err, ErrNoProcess) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list the processes of user %d: %w", os.Getuid(), err)
		}
		out = append(out, Process{PID: pid, Start: start, Args: args(pid)})
	}
	return out, nil
}

// Env is the environment pid was started with.
func Env(pid int) (map[string]string, error) {
	pairs, err := environ(pid)
	if err != nil {
		return nil, fmt.Errorf("read the environment of process %d: %w", pid, err)
	}
	env := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env, nil
}
