package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestStartRunsTheWorkEntryDetachedIntoItsLog(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "crosschat")
	if err := testjail.WriteExecutable(bin, []byte("#!/bin/sh\necho \"args=$*\"\necho oops >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSCHAT_WORKER_BIN", bin)
	if err := Start(context.Background(), "turn", "--chat", "c1"); err != nil {
		t.Fatal(err)
	}
	dir, err := paths.LogDir()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "worker-turn.log")
	want := "args=work turn --chat c1\noops\n"
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := os.ReadFile(log)
		if string(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q; want %q", log, got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartReportsAMissingBinary(t *testing.T) {
	t.Setenv("CROSSCHAT_WORKER_BIN", "/nonexistent/crosschat")
	err := Start(context.Background(), "finish")
	if want := "worker finish: start /nonexistent/crosschat: fork/exec /nonexistent/crosschat: no such file or directory"; err == nil || err.Error() != want {
		t.Fatalf("Start = %v; want %s", err, want)
	}
}
