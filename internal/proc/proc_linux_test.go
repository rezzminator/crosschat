package proc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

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
