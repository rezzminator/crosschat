package proc

import (
	"bytes"
	"fmt"

	"golang.org/x/sys/unix"
)

// Executable is the path of the program pid runs: the executable path
// kern.procargs2 holds after argc.
func Executable(pid int) (string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", fmt.Errorf("read executable of process %d: %w", pid, err)
	}
	if len(raw) < 4 {
		return "", fmt.Errorf("read executable of process %d: procargs2 is %d bytes", pid, len(raw))
	}
	end := bytes.IndexByte(raw[4:], 0)
	if end <= 0 {
		return "", fmt.Errorf("read executable of process %d: no path in procargs2", pid)
	}
	return string(raw[4 : 4+end]), nil
}
