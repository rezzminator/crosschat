package proc

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
)

// List is every process of this user. A process that ends while it is read
// is left out; a process table that cannot be read is an error.
func List() ([]Process, error) { return Matching(func([]string) bool { return true }) }

// scanners is how many processes Matching reads at a time.
const scanners = 8

// startOf is Start, a variable so a test sees which processes Matching asks of.
var startOf = Start

// Matching is List of the processes whose arguments keep takes; of the others
// it reads nothing more. keep is called from several goroutines.
func Matching(keep func(args []string) bool) ([]Process, error) {
	pids, err := own()
	if err != nil {
		return nil, fmt.Errorf("list the processes of user %d: %w", os.Getuid(), err)
	}
	found, errs := make([]Process, len(pids)), make([]error, scanners)
	var wg sync.WaitGroup
	for n := range scanners {
		wg.Go(func() {
			for i := n; i < len(pids); i += scanners {
				words := args(pids[i])
				if !keep(words) {
					continue
				}
				start, err := startOf(pids[i])
				if errors.Is(err, ErrNoProcess) {
					continue
				}
				if err != nil {
					errs[n] = err
					return
				}
				if words = args(pids[i]); !keep(words) { // the pid was reused since the first read
					continue
				}
				found[i] = Process{PID: pids[i], Start: start, Args: words}
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("list the processes of user %d: %w", os.Getuid(), err)
	}
	return slices.DeleteFunc(found, func(p Process) bool { return p.PID == 0 }), nil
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
