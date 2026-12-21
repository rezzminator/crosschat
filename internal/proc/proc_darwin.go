package proc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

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

// args reads kern.procargs2: argc, the executable path, padding, then argc
// NUL-terminated arguments. A process of another user reads as no arguments.
func args(pid int) []string {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return nil
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return nil
	}
	rest = rest[end:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	var out []string
	for len(out) < argc && len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			end = len(rest)
		}
		out = append(out, string(rest[:end]))
		if end == len(rest) {
			break
		}
		rest = rest[end+1:]
	}
	return out
}
