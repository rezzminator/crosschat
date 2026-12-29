package adopt

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
)

// nextProgram and nextGate make this test binary a launcher between two
// programs: its first thread has ended, and once the gate opens another one
// runs the shell script nextProgram in its place.
const nextProgram, nextGate = "CROSSCHAT_TEST_NEXT_PROGRAM", "CROSSCHAT_TEST_NEXT_GATE"

func init() { // the one place a goroutine is sure to be on the process's first thread
	script := os.Getenv(nextProgram)
	if script == "" {
		return
	}
	go func() {
		_, err := os.ReadFile(os.Getenv(nextGate))
		if err == nil {
			err = syscall.Exec("/bin/sh", []string{"pfm", "-c", script}, os.Environ())
		}
		panic(err)
	}()
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

// betweenPrograms returns once the kernel shows p as a launcher between two programs.
func betweenPrograms(t *testing.T, p proc.Process) {
	t.Helper()
	var raw []byte
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var err error
		if raw, err = os.ReadFile(fmt.Sprintf("/proc/%d/stat", p.PID)); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), ") Z ") {
			return
		}
	}
	t.Fatalf("process %d still shows its first thread after 10 s: %s", p.PID, raw)
}

// A launcher with threads shows the state of a dead process for a moment each
// time it runs its next program: a reader then keeps its chat, and so the
// launch a reload repeats.
func TestReapKeepsTheChatOfALauncherSeenBetweenTwoPrograms(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ engine, homeVar string }{{"codex", "CODEX_HOME"}, {"claude", "CLAUDE_CONFIG_DIR"}} {
		t.Run(row.engine, func(t *testing.T) {
			ctx := context.Background()
			reg, home := openTemp(t), t.TempDir()
			held, open := fifo(t)
			t.Setenv(nextProgram, running(engineBin(t, row.engine), waiting))
			t.Setenv(nextGate, held)
			minted, host := hosted(t, reg, row.engine, row.homeVar+"="+home, fmt.Sprintf("exec '%s'", self))
			betweenPrograms(t, host)
			if err := reg.Reap(ctx); err != nil {
				t.Fatal(err)
			}
			c, err := reg.Get(ctx, minted.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			if got := kept(c) + c.EndReason; got != kept(minted) {
				t.Errorf("chat after Reap =\n %s\nwant\n %s", got, kept(minted))
			}
			open()
			engine := descend(t, host, row.engine)
			session := minted.SessionID
			if row.engine == "claude" { // it names its session, and the chat, from the start
				session, minted.Name = "s1", "pier"
				claudeSession(t, home, engine, session, "idle")
			}
			onlyChat(t, scanned(t, reg), minted, engine, session)
		})
	}
}
