package proc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// read takes ppid (field 4) and starttime (field 22) from /proc/{pid}/stat;
// the command name (field 2) may hold spaces and parentheses, so fields are
// counted after its last ')'.
func read(pid int) (facts, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) {
		return facts{}, ErrNoProcess
	}
	if err != nil {
		return facts{}, fmt.Errorf("read process %d: %w", pid, err)
	}
	close := bytes.LastIndexByte(raw, ')')
	if close < 0 {
		return facts{}, fmt.Errorf("read process %d: malformed stat %q", pid, raw)
	}
	fields := strings.Fields(string(raw[close+1:]))
	// fields[0] is field 3 (state), so field n is fields[n-3].
	if len(fields) < 20 {
		return facts{}, fmt.Errorf("read process %d: stat has %d fields after the name", pid, len(fields))
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return facts{}, ErrNoProcess
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return facts{}, fmt.Errorf("read process %d: ppid %q: %w", pid, fields[1], err)
	}
	return facts{ppid: ppid, start: fields[19]}, nil
}

func args(pid int) []string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}
