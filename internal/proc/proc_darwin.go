package proc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// zombie is SZOMB: an exited process its parent has not reaped is not alive.
const zombie = 5

// exiting is P_WEXIT in kinfo_proc's p_flag: the process is on its way out,
// where one stuck in the kernel can stay for days.
const exiting = 0x2000

// kernelStrings name what the kernel hands a new program after its environment
// (its "apple" strings), those that can come first: pads to a word boundary
// alone part the two, so one environment in eight runs straight into them.
// Each holds a 0x value, or none once the process's libraries have cleared it:
// a user's variable that only shares the name is one of the environment.
var kernelStrings = []string{"pfz", "stack_guard", "malloc_entropy", "ptr_munge", "main_stack"}

// argArea is a process's kern.procargs2, a variable so a test gives one.
var argArea = func(pid int) ([]byte, error) { return unix.SysctlRaw("kern.procargs2", pid) }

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

// environ is fs.ErrPermission where the kernel shows no environment: it keeps
// that of macOS's own programs to itself (System Integrity Protection) and
// still answers, so an empty one cannot be told from a withheld one.
func environ(pid int) ([]string, error) {
	_, env, err := procargs(pid)
	if err == nil && len(env) == 0 {
		return nil, fmt.Errorf("the kernel shows none: %w", fs.ErrPermission)
	}
	return env, err
}

// procargs reads kern.procargs2: argc, the executable path, padding, then argc
// NUL-terminated arguments and the environment, ended by an empty string or,
// where macOS 15 leaves none, by the kernel's own strings.
func procargs(pid int) (argv, env []string, err error) {
	var raw []byte
	// XNU answers EINVAL for a pid it no longer holds, for one it is taking down
	// and for one it is loading a program into, which settles within moments.
	for try := 1; ; try++ {
		raw, err = argArea(pid)
		if !errors.Is(err, unix.EINVAL) {
			break
		}
		if leaving(pid) {
			return nil, nil, ErrNoProcess
		}
		if try == settleReads {
			break
		}
		time.Sleep(settleWait)
	}
	if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EIO) {
		return nil, nil, ErrNoProcess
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
		name, value, _ := strings.Cut(kv, "=")
		if kv == "" || slices.Contains(kernelStrings, name) && (value == "" || strings.HasPrefix(value, "0x")) {
			break
		}
		env = append(env, kv)
	}
	return words[:argc], env, nil
}

// leaving is whether pid is gone or on its way out. A process that cannot be
// read is neither.
func leaving(pid int) bool {
	if _, err := read(pid); errors.Is(err, ErrNoProcess) {
		return true
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && int(info.Proc.P_pid) == pid && info.Proc.P_flag&exiting != 0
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

// Dir is the folder pid works in, from proc_info(2): its PWD variable is what
// whoever started it said, stale or absent.
func Dir(pid int) (string, error) {
	const (
		callPIDInfo  = 2    // PROC_INFO_CALL_PIDINFO
		vnodePaths   = 9    // PROC_PIDVNODEPATHINFO
		size         = 2352 // struct proc_vnodepathinfo
		cwdPathStart = 152  // its pvi_cdir.vip_path
		pathSize     = 1024 // MAXPATHLEN
	)
	buf := make([]byte, size)
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, callPIDInfo, uintptr(pid), vnodePaths, 0, uintptr(unsafe.Pointer(&buf[0])), size)
	switch {
	case errno == unix.ESRCH:
		return "", fmt.Errorf("read the folder of process %d: %w", pid, ErrNoProcess)
	case errno != 0:
		return "", fmt.Errorf("read the folder of process %d: %w", pid, errno)
	case n != size:
		return "", fmt.Errorf("read the folder of process %d: the kernel returned %d bytes, not %d", pid, n, size)
	}
	dir, _, _ := bytes.Cut(buf[cwdPathStart:cwdPathStart+pathSize], []byte{0})
	if len(dir) == 0 {
		return "", fmt.Errorf("read the folder of process %d: the kernel names none", pid)
	}
	return string(dir), nil
}

// TTY is the terminal pid runs in, as a path under /dev, "" for none.
func TTY(pid int) (string, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.EIO) || errors.Is(err, unix.ESRCH) || (err == nil && int(info.Proc.P_pid) != pid) {
		return "", ErrNoProcess
	}
	if err != nil {
		return "", fmt.Errorf("read the terminal of process %d: %w", pid, err)
	}
	if info.Eproc.Tdev == -1 {
		return "", nil
	}
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return "", fmt.Errorf("read the terminal of process %d: %w", pid, err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "ttys") { // "tty" itself is whichever terminal asks
			continue
		}
		var st unix.Stat_t
		if unix.Stat("/dev/"+e.Name(), &st) == nil && st.Rdev == info.Eproc.Tdev {
			return e.Name(), nil
		}
	}
	return "", nil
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
