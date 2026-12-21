package proc

import (
	"fmt"
	"os"
)

// Executable is the path of the program pid runs: the /proc/{pid}/exe link.
func Executable(pid int) (string, error) {
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", fmt.Errorf("read executable of process %d: %w", pid, err)
	}
	return path, nil
}
