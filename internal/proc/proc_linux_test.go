package proc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// execsUntil makes this test binary run itself over and over, from a thread that
// is not its first, until the Unix time it names.
const execsUntil = "CROSSCHAT_TEST_EXECS_UNTIL"

func init() {
	until, err := strconv.ParseInt(os.Getenv(execsUntil), 10, 64)
	if err != nil {
		return
	}
	if time.Now().Unix() >= until {
		os.Exit(0)
	}
	failed := make(chan error)
	go func() { // init holds the first thread, so this runs on another
		runtime.LockOSThread()
		failed <- syscall.Exec("/proc/self/exe", os.Args, os.Environ())
	}()
	fmt.Fprintln(os.Stderr, <-failed)
	os.Exit(1)
}

func TestEnvAndDirNeverTakeAProcessRunningItsNextProgramForGone(t *testing.T) {
	child := exec.Command(os.Args[0])
	child.Env = append(os.Environ(), execsUntil+"="+strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	reads := 0
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		_, err := Env(child.Process.Pid)
		if errors.Is(err, ErrNoProcess) {
			t.Fatalf("Env of a live process, after %d reads = %v", reads, err)
		}
		if _, err := Dir(child.Process.Pid); err != nil {
			t.Fatalf("Dir of a live process, after %d reads = %v", reads, err)
		}
		if err == nil {
			reads++
		}
	}
	if reads == 0 || !Alive(child.Process.Pid, "") {
		t.Fatalf("%d reads of the process, alive %v; want reads of a live one", reads, Alive(child.Process.Pid, ""))
	}
}

func TestEnvOfAnotherUsersProcessIsRefusedNotGone(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every environment")
	}
	_, err := Env(1)
	if !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrNoProcess) {
		t.Fatalf("Env(1) = %v; want permission denied and a process that is there", err)
	}
}

func TestLeavingTellsADeniedProcessThatIsGoneFromOneThatIsNot(t *testing.T) {
	line := func(state, threads, vsize string) string {
		return fmt.Sprintf("4390 (a) %s 12"+strings.Repeat(" 0", 15)+" %s 0 77 %s\n", state, threads, vsize)
	}
	read := readStat
	t.Cleanup(func() { readStat = read })
	for _, row := range []struct {
		name           string
		stat           string // "" is no process
		final          bool
		gone, changing bool
	}{
		{"running, another user's", line("S", "1", "4096"), true, false, false},
		{"ended, not reaped", line("Z", "1", "0"), false, true, false},
		{"last thread on its way out or into its next program", line("R", "1", "0"), false, false, true},
		{"last thread without memory to the end", line("R", "1", "0"), true, true, false},
		{"first thread let go while others run", line("Z", "3", "0"), true, false, true},
		{"reaped", "", false, true, false},
		{"cut short", "4390 (a) S 12 1\n", true, false, false},
	} {
		readStat = func(string) ([]byte, error) {
			if row.stat == "" {
				return nil, os.ErrNotExist
			}
			return []byte(row.stat), nil
		}
		if gone, changing := leaving(4390, row.final); gone != row.gone || changing != row.changing {
			t.Errorf("%s: leaving = %v, %v; want %v, %v", row.name, gone, changing, row.gone, row.changing)
		}
	}
}

func TestReadOutlastsAMomentWithoutStat(t *testing.T) {
	read0, looks := readStat, 0
	t.Cleanup(func() { readStat = read0 })
	for _, answer := range []error{os.ErrNotExist, syscall.ESRCH} {
		looks = 0
		readStat = func(path string) ([]byte, error) {
			if looks++; looks == 1 {
				return nil, answer
			}
			return read0(path)
		}
		if got, err := read(os.Getpid()); err != nil || got.ppid != os.Getppid() || looks != 2 {
			t.Errorf("read of a live process after %v = %+v, %v in %d looks; want its facts in 2", answer, got, err, looks)
		}
	}
}

func TestListLeavesOutAProcessThatEndsBetweenOpenAndRead(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	stat, read := fmt.Sprintf("/proc/%d/stat", pid), readStat
	var got error // what the kernel answered the read of the ended process
	t.Cleanup(func() { readStat = read })
	readStat = func(path string) ([]byte, error) {
		if path != stat {
			return read(path)
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if err := child.Process.Kill(); err != nil {
			return nil, err
		}
		_ = child.Wait() // killed and reaped: its exit status says nothing
		var raw []byte
		raw, got = io.ReadAll(f)
		return raw, got
	}
	all, err := List()
	if !errors.Is(got, syscall.ESRCH) {
		t.Fatalf("reading %s after the end = %v; want ESRCH", stat, got)
	}
	if err != nil || slices.ContainsFunc(all, func(p Process) bool { return p.PID == pid }) {
		t.Fatalf("List() = %d processes, %v; want no error and no process %d", len(all), err, pid)
	}
}

func TestWrittenFilesLeavesOutADescriptorReusedWhileItIsRead(t *testing.T) {
	held, err := os.Create(filepath.Join(t.TempDir(), "held.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	read, looks := readLink, 0
	t.Cleanup(func() { readLink = read })
	// The first look at held's descriptor still names the file it held before.
	readLink = func(link string) (string, error) {
		path, err := read(link)
		if path == held.Name() {
			if looks++; looks == 1 {
				return "/old/rollout.jsonl", nil
			}
		}
		return path, err
	}
	files, err := WrittenFiles(os.Getpid())
	if err != nil || looks != 2 || slices.Contains(files, "/old/rollout.jsonl") {
		t.Errorf("WrittenFiles after %d looks = %q, %v; want no /old/rollout.jsonl", looks, files, err)
	}
}

// readFacts is read with its error's text.
func readFacts(pid int) (facts, string) {
	got, err := read(pid)
	if err != nil {
		return got, err.Error()
	}
	return got, ""
}

func TestReadTellsAProcessBetweenTwoProgramsFromADeadOne(t *testing.T) {
	const pid = 4390
	line := func(state, ppid, threads string) string {
		return fmt.Sprintf("%d (a) b) %s %s"+strings.Repeat(" 0", 15)+" %s 0 77 0\n", pid, state, ppid, threads)
	}
	read := readStat
	t.Cleanup(func() { readStat = read })
	for _, row := range []struct {
		name  string
		reads []string // what each look at the file finds, the last one from then on; "" is no process
		want  facts
		err   string
		alive bool
	}{
		{"running", []string{line("S", "12", "1")}, facts{12, "77"}, "", true},
		{"first thread ended, one more runs", []string{line("Z", "12", "2")}, facts{12, "77"}, "", true},
		{"let go while others run", []string{line("X", "12", "2")}, facts{12, "77"}, "", true},
		{"handed to the thread that runs the next program", []string{line("X", "0", "0"), line("R", "12", "1")}, facts{12, "77"}, "", true},
		{"ended, not reaped", []string{line("Z", "12", "1")}, facts{}, "no such process", false},
		{"ended, being reaped", []string{line("X", "12", "1")}, facts{}, "no such process", false},
		{"reaped under the read", []string{line("X", "0", "0"), ""}, facts{}, "no such process", false},
		{"never settles", []string{line("Z", "0", "0")}, facts{}, "read process 4390: stat shows no thread in 100 reads", true},
		{"cut short", []string{"4390 (a) S 12 1\n"}, facts{}, "read process 4390: stat has 3 fields after the name", true},
		{"empty", []string{"\n"}, facts{}, `read process 4390: malformed stat "\n"`, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			look := 0
			readStat = func(string) ([]byte, error) {
				raw := row.reads[min(look, len(row.reads)-1)]
				look++
				if raw == "" {
					return nil, os.ErrNotExist
				}
				return []byte(raw), nil
			}
			got, err := readFacts(pid)
			if got != row.want || err != row.err {
				t.Errorf("read = %+v, %q; want %+v, %q", got, err, row.want, row.err)
			}
			look = 0
			if alive := Alive(pid, "77"); alive != row.alive {
				t.Errorf("Alive = %v; want %v", alive, row.alive)
			}
		})
	}
}

func TestDirOfAProcessThatEndedButWasNotReapedIsGone(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Wait() })
	if dir, err := Dir(child.Process.Pid); err != nil || dir == "" {
		t.Fatalf("Dir of a live process = %q, %v", dir, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; {
		dir, err := Dir(child.Process.Pid)
		if errors.Is(err, ErrNoProcess) {
			return
		}
		if err != nil || time.Now().After(end) {
			t.Fatalf("Dir of an ended process = %q, %v; want ErrNoProcess", dir, err)
		}
	}
}
