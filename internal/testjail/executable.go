package testjail

import (
	"os"
	"syscall"
)

// WriteExecutable writes a fake program holding the fork lock, so no
// concurrent exec inherits its open write descriptor (ETXTBSY).
func WriteExecutable(path string, body []byte, mode os.FileMode) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(path, body, mode)
}
