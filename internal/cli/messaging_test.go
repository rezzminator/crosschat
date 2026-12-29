package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/tools"
)

// seedEnded records an ended chat per name in the registry the verbs open.
func seedEnded(t *testing.T, names ...string) {
	t.Helper()
	t.Setenv("CROSSCHAT_STATE", t.TempDir())
	ctx := context.Background()
	reg, err := open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	for _, n := range names {
		for _, kind := range []registry.Kind{registry.Start, registry.End} {
			if _, err := reg.Record(ctx, registry.Event{Kind: kind, Engine: "codex", SessionID: "s-" + n, Name: n, NameSource: "user", Directory: "/work/" + n, Source: "exit"}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.New("broke"), 1},
		{fmt.Errorf("ask: %w", errUsage), 2},
		{fmt.Errorf("ask: %w", tools.ErrNotRunning), 3},
		{fmt.Errorf("capture: %w", terminal.ErrOwnerEnded), 3},
		{fmt.Errorf("ask: %w", registry.ErrNoChat), 4},
		{fmt.Errorf("ask: %w", tools.ErrAskTimeout), 5},
		{fmt.Errorf("ask: %w", tools.ErrAskUndelivered), 6},
		{&tools.PartialError{Text: "answer", Err: fmt.Errorf("ask: %w", tools.ErrAskSuperseded)}, 7},
		{fmt.Errorf("ask: %w", tools.ErrAskTurnFailed), 8},
	} {
		if got := exitCode(tc.err); got != tc.want {
			t.Errorf("exitCode(%v) = %d; want %d", tc.err, got, tc.want)
		}
	}
}

func TestMessagingVerbsRefuseWhatTheyCannotRun(t *testing.T) {
	seedEnded(t, "gamma")
	big := filepath.Join(t.TempDir(), "big.txt")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), registry.MaxBody+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"call"}, 2, "crosschat call: needs TO and MESSAGE\n"},
		{[]string{"call", "gamma"}, 2, "crosschat call: needs TO and MESSAGE\n"},
		{[]string{"call", "--to", "gamma,,beta", "hi"}, 2, "crosschat call: --to \"gamma,,beta\" has an empty address\n"},
		{[]string{"call", "--file", "x", "gamma", "hi"}, 2, "crosschat call: --file replaces the MESSAGE argument\n"},
		{[]string{"call", "--file", "/nonexistent/message.txt", "gamma"}, 1, "crosschat: call: read --file: open /nonexistent/message.txt: no such file or directory\n"},
		{[]string{"call", "--file", "/dev/zero", "gamma"}, 1, "crosschat: call: read --file: /dev/zero is not a regular file\n"},
		{[]string{"call", "--file", big, "gamma"}, 1, "crosschat: call: read --file: " + big + " is 262145 bytes, over the 262144-byte limit\n"},
		{[]string{"ask", "--timeout", "soon", "gamma", "q"}, 2, "crosschat ask: --timeout \"soon\" is not a number of seconds\n"},
		{[]string{"ask", "gamma", "q"}, 3, "crosschat: ask: the chat is not running\n"},
		{[]string{"ask", "nobody", "q"}, 4, "crosschat: no chat matches \"nobody\"\n"},
		{[]string{"schedule"}, 2, "crosschat schedule: needs set, ls or rm\n"},
		{[]string{"schedule", "fly"}, 2, "crosschat schedule: \"fly\" is not set, ls or rm\n"},
		{[]string{"schedule", "rm", "abc"}, 2, "crosschat schedule: rm takes one schedule id\n"},
		{[]string{"schedule", "ls", "x"}, 2, "crosschat schedule: ls takes no arguments\n"},
		{[]string{"schedule", "set", "--chat", "gamma", "gamma", "--in", "1h", "--prompt", "p"}, 2, "crosschat schedule: give the chat once, as CHAT or --chat\n"},
		{[]string{"schedule", "set", "--in", "1h", "--prompt", "p", "gamma"}, 0, ""},
		{[]string{"schedule", "set", "--in", "0s", "--prompt", "p", "gamma"}, 1, "crosschat: schedule: in: interval \"0s\" is too short: minimum 1s\n"},
		{[]string{"watch"}, 2, "crosschat watch: needs a chat or a glob\n"},
		{[]string{"watch", "--no-working", "gamma"}, 2, "crosschat watch: --quiet-after and --no-working need --transitions\n"},
		{[]string{"watch", "--poll", "x", "gamma"}, 2, "crosschat watch: --poll \"x\" is not a number of seconds\n"},
		{[]string{"watch", "g-[1"}, 2, "crosschat: usage: watch target is not a valid pattern: \"g-[1\": syntax error in pattern\n"},
		{[]string{"watch", "nobody"}, 4, "crosschat: no chat matches \"nobody\"\n"},
	} {
		code, _, errOut := runCLI(t, "", tc.args...)
		if code != tc.code || errOut != tc.stderr {
			t.Errorf("%v = %d, stderr %q; want %d, stderr %q", tc.args, code, errOut, tc.code, tc.stderr)
		}
	}
}

func TestCallSendsEveryRowAndEveryReceiver(t *testing.T) {
	seedEnded(t, "gamma", "delta")
	file := filepath.Join(t.TempDir(), "message.txt")
	if err := os.WriteFile(file, []byte("from a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(t, "", "call", "--force-now", "--then", "second", "--then", "third", "--file", file, "gamma")
	queued := ` (ended): queued: the receiver is not running; it gets the message when it is resumed`
	if code != 0 || out != "message 1 to \"gamma\""+queued+"\n" || errOut != "" {
		t.Fatalf("call with rows = %d, %q, %q", code, out, errOut)
	}
	code, out, _ = runCLI(t, "", "call", "--to", "gamma,delta", "--json", "all")
	var each struct {
		Targets []struct {
			Target string `json:"target"`
			Call   struct {
				MessageID int64 `json:"message_id"`
			} `json:"call"`
		} `json:"targets"`
	}
	if err := json.Unmarshal([]byte(out), &each); code != 0 || err != nil || len(each.Targets) != 2 || each.Targets[0].Target != "gamma" || each.Targets[1].Target != "delta" || each.Targets[0].Call.MessageID+each.Targets[1].Call.MessageID != 9 || each.Targets[0].Call.MessageID < 4 || each.Targets[1].Call.MessageID < 4 {
		t.Fatalf("call --to --json = %d, %v, %s; want gamma then delta, as messages 4 and 5 in either order", code, err, out)
	}
	ctx := context.Background()
	reg, err := open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	for i, want := range []struct {
		body      string
		after     int64
		interrupt bool
	}{{"from a file\n", 0, true}, {"second", 1, false}, {"third", 2, false}} {
		m, err := reg.Message(ctx, int64(i+1))
		if err != nil || m.Body != want.body || m.AfterID != want.after || m.Interrupt != want.interrupt {
			t.Errorf("message %d = %q after %d interrupt %v, %v; want %q after %d interrupt %v", i+1, m.Body, m.AfterID, m.Interrupt, err, want.body, want.after, want.interrupt)
		}
	}
}

func TestStatusExitsThreeForAnEndedChat(t *testing.T) {
	seedEnded(t, "gamma")
	code, out, _ := runCLI(t, "", "status", "gamma", "--json")
	var s struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &s); code != 3 || err != nil || s.State != "ended" {
		t.Errorf("status of an ended chat = %d, %v, %q; want exit 3 and its state ended", code, err, out)
	}
}

func TestScheduleVerbSetListRemove(t *testing.T) {
	seedEnded(t, "gamma")
	code, out, errOut := runCLI(t, "", "schedule", "set", "--every", "2h", "--prompt", "check in", "gamma", "--json")
	var row struct {
		ID    int64  `json:"schedule_id"`
		To    string `json:"to"`
		Every string `json:"every"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal([]byte(out), &row); code != 0 || err != nil || row.ID != 1 || row.To != "gamma" || row.Every != "2h0m0s" || row.Body != "check in" {
		t.Fatalf("schedule set = %d, %v, %q, %q; want schedule 1 to gamma every 2h0m0s", code, err, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "schedule", "ls")
	if fields := strings.Split(strings.TrimSpace(out), "\t"); code != 0 || len(fields) != 5 || fields[0] != "1" || fields[1] != "gamma" || fields[3] != "2h0m0s" || fields[4] != "check in" {
		t.Errorf("schedule ls = %d, %q, %q; want one row: 1, gamma, time, 2h0m0s, check in", code, out, errOut)
	}
	if code, out, _ = runCLI(t, "", "schedule", "rm", "1"); code != 0 || out != "removed schedule 1\n" {
		t.Errorf("schedule rm = %d, %q", code, out)
	}
	if code, out, _ = runCLI(t, "", "schedule", "ls"); code != 0 || out != "no schedules\n" {
		t.Errorf("schedule ls after rm = %d, %q", code, out)
	}
}

func TestScheduleAndCallTakeWake(t *testing.T) {
	seedEnded(t, "gamma")
	t.Setenv("CROSSCHAT_WORKER_BIN", "/usr/bin/true")
	code, out, errOut := runCLI(t, "", "schedule", "set", "--in", "1h", "--wake", "--prompt", "x", "gamma", "--json")
	var row struct {
		Wake bool `json:"wake"`
	}
	if err := json.Unmarshal([]byte(out), &row); code != 0 || err != nil || !row.Wake {
		t.Fatalf("schedule set --wake = %d, %q, %q; want wake true", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "call", "--wake", "gamma", "hi")
	if code != 0 || out != "message 1 to \"gamma\" (ended): queued: the receiver is not running; one headless turn delivers it\n" {
		t.Errorf("call --wake = %d, %q, %q", code, out, errOut)
	}
}

func TestWatchPrintsAnEndedChatAndExitsThree(t *testing.T) {
	seedEnded(t, "gamma")
	start := time.Now()
	code, out, _ := runCLI(t, "", "watch", "gamma")
	if code != 3 || out != "EXIT gamma\n" || time.Since(start) > 5*time.Second {
		t.Errorf("watch of an ended chat = %d, %q; want EXIT gamma and exit 3", code, out)
	}
}
