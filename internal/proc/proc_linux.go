package proc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// readStat is how read reads a stat file: a test ends the process between
// its open and its read.
var readStat = os.ReadFile

// statReads bounds how often read looks again at a pid caught changing hands.
const statReads = 100

// A pid with neither a stat nor an answer to a signal is looked at goneReads times, goneWait apart, before it is gone.
const (
	goneReads = 3
	goneWait  = 500 * time.Microsecond
)

// read takes ppid (field 4), the thread count (field 20) and starttime (field
// 22) from /proc/{pid}/stat. A process with several threads shows state Z while
// it runs its next program (execve) and once its first thread has ended: it is
// gone only when no other thread is left. A thread count of 0 is a task the
// kernel has just let go of: the pid is with its successor, or with nobody, at
// the next read.
func read(pid int) (facts, error) {
	for range statReads {
		fields, err := statFields(pid)
		if err != nil {
			return facts{}, err
		}
		threads := fields[17]
		if threads == "0" {
			continue
		}
		if (fields[0] == "Z" || fields[0] == "X") && threads == "1" {
			return facts{}, ErrNoProcess
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			return facts{}, fmt.Errorf("read process %d: ppid %q: %w", pid, fields[1], err)
		}
		return facts{ppid: ppid, start: fields[19]}, nil
	}
	return facts{}, fmt.Errorf("read process %d: stat shows no thread in %d reads", pid, statReads)
}

// statFields is /proc/{pid}/stat from field 3 (state) on, so field n is
// fields[n-3], through field 22 at least; the command name (field 2) may hold spaces and
// parentheses, so fields are counted after its last ')'.
func statFields(pid int) ([]string, error) {
	path := fmt.Sprintf("/proc/%d/stat", pid)
	raw, err := readStat(path)
	for try := 1; noProcess(err); try++ {
		// A pid passing to the thread that runs the next program (execve) shows no stat for a moment, and now and
		// then takes no signal either: only a process that stays away from both has ended.
		wait := settleWait
		if err := syscall.Kill(pid, 0); err != nil {
			if errors.Is(err, syscall.EPERM) || try == goneReads {
				return nil, ErrNoProcess
			}
			wait = goneWait
		}
		if try == settleReads {
			return nil, ErrNoProcess
		}
		time.Sleep(wait)
		raw, err = readStat(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read process %d: %w", pid, err)
	}
	close := bytes.LastIndexByte(raw, ')')
	if close < 0 {
		return nil, fmt.Errorf("read process %d: malformed stat %q", pid, raw)
	}
	fields := strings.Fields(string(raw[close+1:]))
	if len(fields) < 20 {
		return nil, fmt.Errorf("read process %d: stat has %d fields after the name", pid, len(fields))
	}
	return fields, nil
}

// noProcess reports whether err is /proc's answer that nobody holds the pid; ESRCH comes when it ended after the open.
func noProcess(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func args(pid int) []string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

// own is the pids of this user's processes.
func own() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue // it ended
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Getuid() {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func environ(pid int) ([]string, error) {
	for try := 1; ; try++ {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		// A live process running its next program answers any of these too.
		missing := noProcess(err)
		if missing || errors.Is(err, os.ErrPermission) {
			gone, changing := leaving(pid, try == settleReads)
			if gone {
				return nil, ErrNoProcess
			}
			if (missing || changing) && try < settleReads {
				time.Sleep(settleWait)
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		return strings.Split(string(raw), "\x00"), nil
	}
}

// leaving reads why the kernel refused pid's environment. gone: nobody holds the
// pid, or its last thread has ended, or still shows no memory at the last look
// (final). changing: it shows no memory, as a live process does for a moment
// while it runs its next program (execve) and any does as it exits. Neither: a
// process this user may not read, or a stat that cannot be read.
func leaving(pid int, final bool) (gone, changing bool) {
	fields, err := statFields(pid)
	if err != nil {
		return errors.Is(err, ErrNoProcess), false
	}
	if len(fields) <= 20 || fields[20] != "0" { // vsize, field 23
		return false, false
	}
	ended := fields[0] == "Z" || fields[0] == "X"
	gone = fields[17] == "1" && (ended || final)
	return gone, !gone
}

// Dir is the folder pid works in now. A process on its way out has no folder a moment before it has ended.
func Dir(pid int) (string, error) {
	for try := 1; ; try++ {
		dir, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
		if noProcess(err) {
			if _, readErr := read(pid); try < settleReads && !errors.Is(readErr, ErrNoProcess) {
				time.Sleep(settleWait)
				continue
			}
			err = ErrNoProcess
		}
		if err != nil {
			return "", fmt.Errorf("read the folder of process %d: %w", pid, err)
		}
		return dir, nil
	}
}

// readLink is how one reads where a descriptor leads: a test reuses the
// descriptor between the two reads.
var readLink = os.Readlink

// TTY is the terminal pid reads its input from, as a path under /dev, "" for none.
func TTY(pid int) (string, error) {
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid))
	if noProcess(err) {
		if _, err := read(pid); errors.Is(err, ErrNoProcess) {
			return "", ErrNoProcess
		}
		return "", nil // it has no input
	}
	if err != nil {
		return "", fmt.Errorf("read the terminal of process %d: %w", pid, err)
	}
	name, ok := strings.CutPrefix(path, "/dev/")
	if !ok || !strings.HasPrefix(name, "pts/") && !strings.HasPrefix(name, "tty") {
		return "", nil
	}
	return name, nil
}

// WrittenFiles is the paths of the files pid holds open for writing.
func WrittenFiles(pid int) ([]string, error) {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list the open files of process %d: %w", pid, err)
	}
	var out []string
	for _, entry := range entries {
		path, err := readLink(dir + "/" + entry.Name())
		if err != nil || !strings.HasPrefix(path, "/") {
			continue
		}
		writes, err := opensToWrite(pid, entry.Name())
		if noProcess(err) { // closed meanwhile
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list the open files of process %d: %w", pid, err)
		}
		// The flags are the named file's only if the descriptor still leads there.
		if now, err := readLink(dir + "/" + entry.Name()); writes && err == nil && now == path {
			out = append(out, path)
		}
	}
	return out, nil
}

// opensToWrite reads off fdinfo's octal flags whether pid's descriptor fd may write.
func opensToWrite(pid int, fd string) (bool, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/fdinfo/%s", pid, fd))
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "flags:"); ok {
			flags, err := strconv.ParseUint(strings.TrimSpace(v), 8, 64)
			if err != nil {
				return false, fmt.Errorf("descriptor %s: flags %q: %w", fd, v, err)
			}
			return flags&syscall.O_ACCMODE != syscall.O_RDONLY, nil
		}
	}
	return false, fmt.Errorf("descriptor %s: fdinfo has no flags", fd)
}

// clockTicks is USER_HZ, the unit of a start time in /proc/{pid}/stat: 100 on
// every architecture Go runs on.
const clockTicks = 100

// StartedAt is the wall time of a recorded start time, to about a second.
func StartedAt(start string) (time.Time, error) {
	ticks, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("start time %q: %w", start, err)
	}
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, fmt.Errorf("read the boot time: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, fmt.Errorf("read the boot time: %w", err)
			}
			return time.Unix(boot, 0).Add(time.Duration(ticks) * time.Second / clockTicks), nil
		}
	}
	return time.Time{}, errors.New("read the boot time: /proc/stat has no btime")
}
