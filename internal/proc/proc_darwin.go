package proc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// zombie is SZOMB: an exited process its parent has not reaped is not alive.
const zombie = 5

func read(pid int) (facts, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.EIO) || errors.Is(err, unix.ESRCH) || (err == nil && int(info.Proc.P_pid) != pid) {
		return facts{}, ErrNoProcess
	}
	if err != nil {
		return facts{}, fmt.Errorf("read process %d: %w", pid, err)
	}
	if info.Proc.P_stat == zombie {
		return facts{}, ErrNoProcess
	}
	start := info.Proc.P_starttime
	return facts{ppid: int(info.Eproc.Ppid), start: fmt.Sprintf("%d.%06d", start.Sec, start.Usec)}, nil
}

// args is pid's arguments. A process of another user reads as none.
func args(pid int) []string {
	argv, _, err := procargs(pid)
	if err != nil {
		return nil
	}
	return argv
}

func environ(pid int) ([]string, error) {
	_, env, err := procargs(pid)
	return env, err
}

// procargs reads kern.procargs2: argc, the executable path, padding, then argc
// NUL-terminated arguments and the environment, ended by an empty string.
func procargs(pid int) (argv, env []string, err error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EIO) {
		return nil, nil, ErrNoProcess
	}
	if errors.Is(err, unix.EINVAL) { // also XNU's answer for a pid it no longer holds
		if _, gone := read(pid); errors.Is(gone, ErrNoProcess) {
			return nil, nil, ErrNoProcess
		}
	}
	if err != nil {
		return nil, nil, err
	}
	if len(raw) < 4 {
		return nil, nil, fmt.Errorf("procargs2 is %d bytes", len(raw))
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	_, rest, ok := bytes.Cut(raw[4:], []byte{0})
	if !ok {
		return nil, nil, errors.New("procargs2 holds no executable path")
	}
	words := strings.Split(string(bytes.TrimLeft(rest, "\x00")), "\x00")
	if len(words) < argc {
		return words, nil, nil
	}
	for _, kv := range words[argc:] {
		if kv == "" {
			break
		}
		env = append(env, kv)
	}
	return words[:argc], env, nil
}

// own is the pids of this user's processes.
func own() ([]int, error) {
	infos, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, info := range infos {
		if pid := int(info.Proc.P_pid); pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// Dir is the folder pid was started in, from its PWD: sysctl does not tell
// where a process works now.
func Dir(pid int) (string, error) {
	env, err := Env(pid)
	if err != nil {
		return "", err
	}
	if env["PWD"] == "" {
		return "", fmt.Errorf("the environment of process %d names no PWD", pid)
	}
	return env["PWD"], nil
}

// WrittenFiles has no source in sysctl: always errors.ErrUnsupported.
func WrittenFiles(pid int) ([]string, error) {
	return nil, fmt.Errorf("list the open files of process %d: %w", pid, errors.ErrUnsupported)
}

// StartedAt is the wall time of a recorded start time.
func StartedAt(start string) (time.Time, error) {
	secs, micros, ok := strings.Cut(start, ".")
	s, err := strconv.ParseInt(secs, 10, 64)
	us, err2 := strconv.ParseInt(micros, 10, 64)
	if !ok || err != nil || err2 != nil {
		return time.Time{}, fmt.Errorf("start time %q is not seconds.microseconds", start)
	}
	return time.Unix(s, us*1000), nil
}
