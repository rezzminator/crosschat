package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// fakeTerminal is a terminal backend that records every call; its panes
// are refs "fake:{n}".
type fakeTerminal struct {
	closes  func(*fakeTerminal) error // what Close does; nil: it works
	mu      sync.Mutex
	calls   []string
	panes   int
	dead    bool                // Alive answers false
	owner   proc.Process        // the owner the last act was asked to prove
	unsure  error               // Alive cannot tell
	screen  string              // what Capture shows, "" a line naming the pane
	typed   func()              // runs when a prompt is typed
	looked  func()              // runs when Alive is asked
	seen    func()              // runs when the screen is captured
	spawned func(chatID string) // runs in the new pane's stead
	running sync.WaitGroup      // what spawned still does; the test's end waits for it
	blank   int                 // so many captures show no input before screen does
	noLook  error               // Capture fails with it
	refused int                 // so many prompts fail
	noTitle error               // Rename fails with it
	respawn func() error        // runs as the pane is respawned; its error fails the respawn
}

func (f *fakeTerminal) log(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
}

func (f *fakeTerminal) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func envLine(env map[string]string) string {
	var kv []string
	for k, v := range env {
		kv = append(kv, k+"="+v)
	}
	sort.Strings(kv)
	return strings.Join(kv, " ")
}

func (f *fakeTerminal) Name() string { return "fake" }
func (f *fakeTerminal) Spawn(_ context.Context, cmd terminal.Command, title, space string) (terminal.Ref, error) {
	f.mu.Lock()
	f.panes++
	ref := terminal.Ref(fmt.Sprintf("fake:%d", f.panes))
	f.mu.Unlock()
	f.log("spawn %s title=%s space=%s dir=%s env=[%s] %s", ref, title, space, cmd.Dir, envLine(cmd.Env), strings.Join(cmd.Argv, " "))
	if f.spawned != nil {
		f.running.Add(1)
		go func() {
			defer f.running.Done()
			f.spawned(cmd.Env["CROSSCHAT_CHAT"])
		}()
	}
	return ref, nil
}
func (f *fakeTerminal) Respawn(_ context.Context, ref terminal.Ref, cmd terminal.Command) (terminal.Ref, error) {
	f.log("respawn %s env=[%s] %s", ref, envLine(cmd.Env), strings.Join(cmd.Argv, " "))
	if f.respawn != nil {
		if err := f.respawn(); err != nil {
			return "", err
		}
	}
	return ref + "r", nil
}
func (f *fakeTerminal) Capture(_ context.Context, ref terminal.Ref, tail int) (string, error) {
	f.log("capture %s %d", ref, tail)
	if f.seen != nil {
		f.seen()
	}
	if f.noLook != nil {
		return "", f.noLook
	}
	if f.blank > 0 {
		f.blank--
	} else if f.screen != "" {
		return f.screen, nil
	}
	return "screen of " + string(ref), nil
}
func (f *fakeTerminal) Keys(_ context.Context, ref terminal.Ref, keys []string, literal bool, pause time.Duration) error {
	f.log("keys %s %v literal=%v pause=%s", ref, keys, literal, pause)
	return nil
}
func (f *fakeTerminal) Prompt(_ context.Context, ref terminal.Ref, text string) error {
	f.log("prompt %s %q", ref, text)
	if f.typed != nil {
		f.typed()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refused > 0 {
		f.refused--
		return errors.New("paste refused")
	}
	return nil
}
func (f *fakeTerminal) Show(_ context.Context, ref, caller terminal.Ref) ([]string, error) {
	f.log("show %s from %q", ref, caller)
	return []string{"attach", string(ref)}, nil
}
func (f *fakeTerminal) Place(_ context.Context, ref terminal.Ref, space string) error {
	f.log("place %s %q", ref, space)
	return nil
}
func (f *fakeTerminal) Rename(_ context.Context, ref terminal.Ref, title string) error {
	f.log("rename %s %q", ref, title)
	return f.noTitle
}
func (f *fakeTerminal) Close(_ context.Context, ref terminal.Ref) error {
	f.log("close %s", ref)
	if f.closes != nil {
		return f.closes(f)
	}
	return nil
}
func (f *fakeTerminal) Alive(context.Context, terminal.Ref) (bool, error) {
	if f.looked != nil {
		f.looked()
	}
	return !f.dead, f.unsure
}

// withFakes installs f as every terminal (nil f: none) and records each
// worker start.
func withFakes(t *testing.T, f *fakeTerminal) *[]string {
	t.Helper()
	var workers []string
	oldFor, oldPick, oldHere, oldStart := registry.TerminalFor, terminalPick, terminalHere, startWorker
	registry.TerminalFor = func(ref terminal.Ref, owner proc.Process) (terminal.Backend, error) {
		if f == nil || !strings.HasPrefix(string(ref), "fake:") {
			return nil, fmt.Errorf("%w: %q", terminal.ErrNoTerminal, string(ref))
		}
		f.mu.Lock() // an ask and its join worker look for the pane at once
		f.owner = owner
		f.mu.Unlock()
		return f, nil
	}
	terminalPick = func(name string) (terminal.Backend, error) {
		if f == nil || name == "none" {
			return nil, nil
		}
		return f, nil
	}
	terminalHere = func(context.Context) (terminal.Ref, error) { return "fake:caller", nil }
	startWorker = func(_ context.Context, kind string, args ...string) error {
		workers = append(workers, kind+" "+strings.Join(args, " "))
		return nil
	}
	t.Cleanup(func() {
		if f != nil {
			f.running.Wait() // before the registry it writes closes
		}
		registry.TerminalFor, terminalPick, terminalHere, startWorker = oldFor, oldPick, oldHere, oldStart
	})
	return &workers
}

// fakeClaude writes a claude binary that appends its argv and the chat it
// runs for to {dir}/argv and prints result as its JSON result.
func fakeClaude(t *testing.T, result string) (bin, argvFile string) {
	t.Helper()
	dir := t.TempDir()
	bin, argvFile = filepath.Join(dir, "claude"), filepath.Join(dir, "argv")
	script := "#!/bin/sh\necho \"$CROSSCHAT_CHAT $*\" >> '" + argvFile + "'\ncat <<'EOF'\n" + result + "\nEOF\n"
	if err := testjail.WriteExecutable(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argvFile
}

func byName(t *testing.T, reg *registry.Registry, name string) registry.Chat {
	t.Helper()
	cs, err := reg.ByName(context.Background(), name)
	if err != nil || len(cs) != 1 {
		t.Fatalf("chat %q: %v, %v", name, cs, err)
	}
	return cs[0]
}

func expect(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s =\n%v\nwant\n%v", what, got, want)
	}
}

func TestPaneChatStartsShowsTakesKeysAndStops(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{}
	workers := withFakes(t, term)
	dir := t.TempDir()

	res, err := run(t, reg, nil, "new", `{"name":"w1","directory":"`+dir+`","model":"haiku","bin":"/opt/claude","prompt":"hi","space":"lab","env":{"K":"V"},"args":["--add-dir","/x"],"attach":true}`)
	if err != nil {
		t.Fatal(err)
	}
	w1 := byName(t, reg, "w1")
	expect(t, "new", res.Text, `started "w1" (`+w1.ChatID+`) in fake:1`)
	expect(t, "new terminal calls", term.took(), []string{
		"spawn fake:1 title=w1 space=lab dir=" + dir + " env=[CODEX_THREAD_ID= CROSSCHAT_CHAT=" + w1.ChatID + " CROSSCHAT_ENV=K CROSSCHAT_SESSION= K=V PI_SESSION_FILE= PI_SESSION_ID=] /opt/claude --session-id " + w1.ChatID + " -n w1 --model haiku --add-dir /x -- hi",
		`show fake:1 from "fake:caller"`,
	})
	expect(t, "new row", []string{w1.Hosting, w1.Terminal, w1.SessionID, w1.State, w1.Origin, w1.Space}, []string{"pane", "fake:1", "pending:" + w1.ChatID, "idle", "created", "lab"})
	expect(t, "new attach", res.Data.(launchData).Attach, []string{"attach", "fake:1"})

	for _, step := range []struct {
		tool, args, text string
		calls            []string
	}{
		{"resolve", `{"chat":"w1"}`, w1.ChatID + "\tclaude\tpending:" + w1.ChatID + "\tidle\tpane\tfake:1", nil},
		{"capture", `{"chat":"w1","tail":5}`, "screen of fake:1", []string{"capture fake:1 5"}},
		{"keys", `{"chat":"w1","keys":["Escape","hi"],"literal":true,"delay":20,"capture":true}`, "screen of fake:1", []string{"keys fake:1 [Escape hi] literal=true pause=20ms", fmt.Sprintf("capture fake:1 %d", terminal.Visible)}},
		{"keys", `{"chat":"w1","keys":["Enter"]}`, "sent 1 key(s) to " + w1.ChatID, []string{"keys fake:1 [Enter] literal=false pause=0s"}},
		{"space", `{"chat":"w1","name":"other"}`, "moved " + w1.ChatID + " to space other", []string{`place fake:1 "other"`}},
		{"space", `{"chat":"w1"}`, "moved " + w1.ChatID + " to the default space", []string{`place fake:1 ""`}},
		{"open", `{"chat":"w1"}`, `opened "w1" (` + w1.ChatID + `) in fake:1`, []string{`show fake:1 from "fake:caller"`}},
		{"switch", `{"chat":"w1"}`, `opened "w1" (` + w1.ChatID + `) in fake:1`, []string{`show fake:1 from "fake:caller"`}},
		{"kill", `{"chat":"w1"}`, `kill pending: "w1" (` + w1.ChatID + `) stops when its turn ends; unkill cancels it`, nil},
		{"unkill", `{"chat":"w1"}`, `cleared the pending kill of "w1" (` + w1.ChatID + `)`, nil},
		{"unkill", `{"chat":"w1"}`, `"w1" (` + w1.ChatID + `) had no pending kill`, nil},
		{"kill", `{"chat":"w1","now":true}`, `killing "w1" (` + w1.ChatID + `) now`, nil},
	} {
		res, err := run(t, reg, nil, step.tool, step.args)
		if err != nil {
			t.Errorf("%s %s: %v", step.tool, step.args, err)
			continue
		}
		expect(t, step.tool+" "+step.args, res.Text, step.text)
		expect(t, step.tool+" "+step.args+" calls", term.took(), step.calls)
	}
	expect(t, "workers", *workers, []string{"finish --chat " + w1.ChatID, "finish --chat " + w1.ChatID + " --now"})
	if c := byName(t, reg, "w1"); c.Space != "" || c.KillAt == 0 {
		t.Errorf("w1 after space and kill --now: space %q kill_at %d; want \"\" and set", c.Space, c.KillAt)
	}

	// The finisher claims the kill and stops the chat: no host recorded
	// yet, so only its window closes.
	if err := WorkFinish(ctx, reg, w1.ChatID, true); err != nil {
		t.Fatal(err)
	}
	c := byName(t, reg, "w1")
	expect(t, "finished", []any{c.State, c.EndReason, c.KillAt}, []any{"ended", "killed", 0})
	expect(t, "finish calls", term.took(), []string{"close fake:1"})

	// end of an ended chat is "not running"; of a running one it stops it.
	if _, err := run(t, reg, nil, "end", `{"chat":"w1"}`); !errors.Is(err, ErrNotRunning) {
		t.Errorf("end of an ended chat = %v; want ErrNotRunning", err)
	}
	if _, err := run(t, reg, nil, "new", `{"name":"w2","directory":"`+dir+`","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	term.took()
	res, err = run(t, reg, nil, "end", `{"chat":"w2"}`)
	w2 := byName(t, reg, "w2")
	expect(t, "end", fmt.Sprint(res.Text, err), `ended "w2" (`+w2.ChatID+`)<nil>`)
	expect(t, "end row", []string{w2.State, w2.EndReason}, []string{"ended", "ended"})
	expect(t, "end calls", term.took(), []string{"close fake:2"})

	// A window nobody can tell to be the chat's stays open; the chat still ends, and end says so.
	if _, err := run(t, reg, nil, "new", `{"name":"w3","directory":"`+dir+`","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	term.took()
	term.panes, term.unsure = 2, errors.New("no answer")
	res, err = run(t, reg, nil, "end", `{"chat":"w3"}`)
	term.unsure = nil
	w3 := byName(t, reg, "w3")
	expect(t, "end with a silent terminal", errText(err), "stopped chat "+w3.ChatID+", but its terminal fake:3 could not be checked and is left open: no answer")
	expect(t, "calls with a silent terminal", term.took(), []string(nil))

	// open in place: the command for this terminal, though a backend could give it a window.
	res, err = run(t, reg, nil, "open", `{"chat":"w2","here":true,"in_place":true}`)
	if err != nil {
		t.Fatal(err)
	}
	inPlace := res.Data.(launchData)
	expect(t, "open in place", []any{inPlace.Run, inPlace.Dir}, []any{[]string{"/opt/claude", "--session-id", w2.ChatID, "-n", "w2"}, dir})
	expect(t, "open in place calls", term.took(), []string(nil))

	// new in place: the command for this terminal, its first arguments kept out of what a later start repeats.
	res, err = run(t, reg, nil, "new", `{"name":"w9","directory":"`+dir+`","bin":"/opt/claude","env":{"K":"V"},"args":["--x"],"first":["--resume","s9"],"here":true}`)
	if err != nil {
		t.Fatal(err)
	}
	w9 := byName(t, reg, "w9")
	inPlace = res.Data.(launchData)
	expect(t, "new in place", []any{inPlace.Run, inPlace.Dir, inPlace.Env, w9.Hosting, w9.Terminal, w9.Launch},
		[]any{[]string{"/opt/claude", "-n", "w9", "--x", "--resume", "s9"}, dir, []string{"CODEX_THREAD_ID=", "CROSSCHAT_CHAT=" + w9.ChatID, "CROSSCHAT_ENV=K", "CROSSCHAT_SESSION=", "K=V", "PI_SESSION_FILE=", "PI_SESSION_ID="}, "pane", "fake:caller", `{"bin":"/opt/claude","args":["--x"],"env":{"K":"V"},"dir":"` + dir + `"}`})
	expect(t, "new in place calls", term.took(), []string(nil))

	// open of the ended chat resumes it in a new window.
	res, err = run(t, reg, nil, "open", `{"chat":"w2"}`)
	expect(t, "open ended", fmt.Sprint(res.Text, err), `opened "w2" (`+w2.ChatID+`) in fake:3<nil>`)
	expect(t, "open ended calls", term.took(), []string{
		"spawn fake:3 title=w2 space= dir=" + dir + " env=[CODEX_THREAD_ID= CROSSCHAT_CHAT=" + w2.ChatID + " CROSSCHAT_ENV= CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] /opt/claude --session-id " + w2.ChatID + " -n w2",
		`show fake:3 from "fake:caller"`,
	})

	// name titles the chat's window too, unless the window holds other panes.
	if _, err := run(t, reg, nil, "new", `{"name":"w3b","directory":"`+dir+`","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	named := byName(t, reg, "w3b")
	term.took()
	for _, row := range []struct {
		to      string
		noTitle error
		suffix  string
		err     string
	}{
		{"w4", nil, "; its window is titled too", ""},
		{"w5", terminal.ErrSharedWindow, "; its window holds other panes and keeps its title", ""},
		{"w6", errors.New("boom"), "", "name: the registry holds the name; the window's title: boom"},
	} {
		term.noTitle = row.noTitle
		res, err = run(t, reg, nil, "name", `{"chat":"`+named.ChatID+`","name":"`+row.to+`"}`)
		if row.err == "" && (err != nil || !strings.HasSuffix(res.Text, row.suffix)) || row.err != "" && (err == nil || err.Error() != row.err) {
			t.Errorf("name %s = %q, %v; want suffix %q, error %q", row.to, res.Text, err, row.suffix, row.err)
		}
		expect(t, "name "+row.to+" calls", term.took(), []string{`rename ` + named.Terminal + ` "` + row.to + `"`})
	}
}

func TestChatsWithoutATerminalAnswerNoTerminal(t *testing.T) {
	reg, _ := fleet(t)
	withFakes(t, nil)
	if _, err := run(t, reg, nil, "new", `{"name":"h1","directory":"/work/h","terminal":"none"}`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tool, args, err string }{
		{"capture", `{"chat":"alpha"}`, "chat " + byName(t, reg, "alpha").ChatID + " runs in a terminal crosschat does not know: no terminal"},
		{"keys", `{"chat":"h1","keys":["Enter"]}`, "chat " + byName(t, reg, "h1").ChatID + " is headless: no terminal"},
		{"space", `{"chat":"h1","name":"x"}`, "chat " + byName(t, reg, "h1").ChatID + " is headless: no terminal"},
		{"open", `{"chat":"h1"}`, "open: no terminal backend to resume chat " + byName(t, reg, "h1").ChatID + " in: no terminal"},
		{"keys", `{"chat":"h1","keys":[]}`, "keys: chat and at least one key are required"},
		{"end", `{"chat":"gamma"}`, "end: chat " + byName(t, reg, "gamma").ChatID + ": the chat is not running"},
	} {
		_, err := run(t, reg, nil, tc.tool, tc.args)
		if err == nil || err.Error() != tc.err {
			t.Errorf("%s %s = %v; want %q", tc.tool, tc.args, err, tc.err)
		}
		if strings.HasSuffix(tc.err, "no terminal") && !errors.Is(err, terminal.ErrNoTerminal) {
			t.Errorf("%s %s = %v; want ErrNoTerminal", tc.tool, tc.args, err)
		}
	}
	// open with here: the command for this terminal instead.
	res, err := run(t, reg, nil, "open", `{"chat":"h1","here":true}`)
	h1 := byName(t, reg, "h1")
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(launchData)
	expect(t, "open here", []any{d.Run, d.Dir, d.Env}, []any{[]string{"claude", "--session-id", h1.ChatID, "-n", "h1"}, "/work/h", []string{"CODEX_THREAD_ID=", "CROSSCHAT_CHAT=" + h1.ChatID, "CROSSCHAT_ENV=", "CROSSCHAT_SESSION=", "PI_SESSION_FILE=", "PI_SESSION_ID="}})
}

func TestHeadlessChatRunsEachTurnAndRecordsItsAnswer(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	workers := withFakes(t, nil)
	bin, argvFile := fakeClaude(t, `{"result":"done it","session_id":"s-head","is_error":false}`)
	dir := t.TempDir()
	// The chat keeps the config home it was started under: a later turn may be
	// started by a process (another engine's waker) that has none.
	t.Setenv("CLAUDE_CONFIG_DIR", "/config/of/the/launcher")

	res, err := run(t, reg, nil, "new", `{"name":"h2","directory":"`+dir+`","bin":"`+bin+`","prompt":"do it"}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	h2 := byName(t, reg, "h2")
	expect(t, "new headless", res.Text, `started "h2" (`+h2.ChatID+`) headless`)
	spec, err := launch.Decode(h2.Launch)
	expect(t, "the launch pins the launcher's config home", []any{spec.Env["CLAUDE_CONFIG_DIR"], err}, []any{"/config/of/the/launcher", error(nil)})
	expect(t, "new headless row", []string{h2.Hosting, h2.SessionID, h2.State}, []string{"headless", "pending:" + h2.ChatID, "idle"})
	if err := WorkTurn(ctx, reg, h2.ChatID); err != nil {
		t.Fatal(err)
	}
	h2 = byName(t, reg, "h2")
	argv, _ := os.ReadFile(argvFile)
	expect(t, "turn argv", string(argv), h2.ChatID+" -p --output-format json --session-id "+h2.ChatID+" -n h2 -- do it\n\n— crosschat message from a shell (tester); it has no reply address.\n")
	expect(t, "after the turn", []any{h2.SessionID, h2.State, h2.LastAnswer, h2.PromptCount, h2.RunnerPID}, []any{"s-head", "idle", "done it", 1, 0})

	// The next message resumes the bound session; a turn error is stored.
	bin2, argvFile2 := fakeClaude(t, `{"result":"","subtype":"error_max_turns","session_id":"s-head","is_error":true}`)
	if _, err := reg.Set(ctx, h2.ChatID, registry.Patch{Launch: ptr(`{"bin":"` + bin2 + `"}`)}); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(t.TempDir(), "started")
	wbin := filepath.Join(t.TempDir(), "worker")
	if err := testjail.WriteExecutable(wbin, []byte("#!/bin/sh\necho \"$*\" >> '"+started+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSCHAT_WORKER_BIN", wbin)
	if _, err := run(t, reg, nil, "call", `{"to":"h2","message":"again"}`); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); len(got) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _ = os.ReadFile(started)
	}
	expect(t, "call starts the headless turn ("+started+")", string(got), "work turn --chat "+h2.ChatID+"\n")
	if err := WorkTurn(ctx, reg, h2.ChatID); err != nil {
		t.Fatal(err)
	}
	argv, _ = os.ReadFile(argvFile2)
	h2 = byName(t, reg, "h2")
	expect(t, "second turn argv", strings.SplitN(string(argv), "\n", 2)[0], h2.ChatID+" -p --output-format json --resume s-head -- again")
	expect(t, "turn error", []any{h2.State, h2.LastError, h2.LastAnswer}, []any{"idle", "error_max_turns", "done it"})

	// branch of the headless chat: a pending chat whose first turn forks.
	res, err = run(t, reg, nil, "branch", `{"chat":"h2","name":"h3","terminal":"none","prompt":"fork it"}`)
	if err != nil {
		t.Fatal(err)
	}
	h3 := byName(t, reg, "h3")
	expect(t, "branch", res.Text, `branched "h3" (`+h3.ChatID+`) headless`)
	if err := WorkTurn(ctx, reg, h3.ChatID); err != nil {
		t.Fatal(err)
	}
	argv, _ = os.ReadFile(argvFile2)
	lines := strings.Split(string(argv), "\n")
	expect(t, "fork argv", lines[len(lines)-4], h3.ChatID+" -p --output-format json --resume s-head --fork-session --session-id "+h3.ChatID+" -n h3 -- fork it")
	expect(t, "branch row", byName(t, reg, "h3").ParentChat, h2.ChatID)

	// kill of a headless chat with no turn running ends it at once.
	res, err = run(t, reg, nil, "kill", `{"chat":"h2"}`)
	expect(t, "kill headless", fmt.Sprint(res.Text, err), `killed "h2" (`+h2.ChatID+`): it had no turn running<nil>`)
	h2 = byName(t, reg, "h2")
	expect(t, "killed headless", []string{h2.State, h2.EndReason}, []string{"ended", "killed"})
	expect(t, "no worker", *workers, []string(nil))
}

func TestReloadRestartsThePaneUnderTheNewLaunch(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{}
	workers := withFakes(t, term)
	if _, err := run(t, reg, nil, "new", `{"name":"r1","directory":"/work/r","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	r1 := byName(t, reg, "r1")
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	self := proc.Process{PID: os.Getpid(), Start: start}
	// The hooks bind the pane's session.
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s-r1", ChatID: r1.ChatID, HostPID: self.PID, HostStart: self.Start}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		screen string
		noLook error
		err    string
	}{
		{draftInput, nil, "reload: chat " + r1.ChatID + ": its input holds a draft (or shows no input); --force reloads anyway"},
		{"", nil, "reload: chat " + r1.ChatID + ": its input holds a draft (or shows no input); --force reloads anyway"},
		{emptyInput, errors.New("no pane"), "reload: chat " + r1.ChatID + ": its input could not be read: no pane; --force reloads anyway"},
	} {
		term.screen, term.noLook = row.screen, row.noLook
		if _, err := run(t, reg, nil, "reload", `{"chat":"r1"}`); err == nil || err.Error() != row.err {
			t.Errorf("reload over %q, %v = %v; want %q", row.screen, row.noLook, err, row.err)
		}
	}
	expect(t, "no worker for a refused reload", *workers, []string(nil))
	term.screen, term.noLook = emptyInput, nil
	term.blank = 3 // a chat still starting draws its input a moment later
	term.took()
	res, err := run(t, reg, nil, "reload", `{"chat":"r1","model":"opus","env":{"A":"1"},"then":["go on"]}`)
	expect(t, "reload", fmt.Sprint(res.Text, err), `reloading "r1" (`+r1.ChatID+`) in fake:1 once its turn ends<nil>`)
	expect(t, "reload worker", *workers, []string{"reload --chat " + r1.ChatID + " --ordered"})
	term.took()
	if err := WorkReload(ctx, reg, r1.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "respawn", term.took(), []string{"respawn fake:1 env=[A=1 CODEX_THREAD_ID= CROSSCHAT_CHAT=" + r1.ChatID + " CROSSCHAT_ENV=A CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] /opt/claude --resume s-r1 --model opus -- go on"})
	expect(t, "owner proven before the respawn", term.owner, self)
	// The chat follows its pane's new ref, and has no host until its new process reports.
	after := byName(t, reg, "r1")
	expect(t, "chat after reload", []any{after.Terminal, after.HostPID, after.HostStart}, []any{"fake:1r", 0, ""})
	msgs, err := reg.Claim(ctx, r1.ChatID, registry.ByWake)
	expect(t, "mail after reload", fmt.Sprint(len(msgs), " ", err), "0 <nil>")

	moved := t.TempDir()
	if _, err := run(t, reg, nil, "reload", `{"chat":"r1","directory":"`+moved+`","force":true}`); err != nil {
		t.Fatal(err)
	}
	expect(t, "folder of the record while the restart waits", byName(t, reg, "r1").Directory, "/work/r")
	if err := WorkReload(ctx, reg, r1.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "folder of the record after reload --directory", byName(t, reg, "r1").Directory, moved)

	// --new: a fresh chat in the same pane; the old one ends replaced.
	var fresh string
	order := func() {
		t.Helper()
		*workers = nil
		res, err := run(t, reg, nil, "reload", `{"chat":"r1","new":true,"force":true}`)
		if err != nil {
			t.Fatal(err)
		}
		fresh = res.Data.(launchData).ChatID
		expect(t, "reload --new worker", *workers, []string{"reload --chat " + r1.ChatID + " --ordered"})
	}
	// A chat minted for a restart that fails is ended and hidden.
	dropped := func() {
		t.Helper()
		n, err := reg.Get(ctx, fresh)
		expect(t, "the chat minted for the failed restart", []any{n.State, n.EndReason, n.KilledAt != 0, err}, []any{"ended", "failed", true, nil})
	}
	order()
	// The old chat ends before its process does, so what runs beside that process reads it replaced; a
	// respawn that fails leaves it running.
	oldNow := func() string {
		old, err := reg.Get(ctx, r1.ChatID)
		return fmt.Sprint(old.State, " ", old.EndReason, " ", old.Name, " ", err)
	}
	var atRespawn string
	noRoom := errors.New("no room")
	term.respawn = func() error {
		atRespawn = oldNow()
		return noRoom
	}
	if err := WorkReload(ctx, reg, r1.ChatID); !errors.Is(err, noRoom) {
		t.Fatalf("reload --new over a failing respawn = %v", err)
	}
	expect(t, "old at the respawn", atRespawn, "ended replaced r1 <nil>")
	expect(t, "old after a failed respawn", oldNow(), "idle  r1 <nil>")
	dropped()
	order()
	// a caller that gives up mid-respawn leaves the old chat running all the same
	cancelled, cancel := context.WithCancel(ctx)
	term.respawn = func() error {
		cancel()
		return cancelled.Err()
	}
	if err := WorkReload(cancelled, reg, r1.ChatID); !errors.Is(err, context.Canceled) {
		t.Fatalf("reload --new over a cancelled respawn = %v", err)
	}
	expect(t, "old after a cancelled respawn", oldNow(), "idle  r1 <nil>")
	dropped()
	term.respawn = nil
	order()
	term.took()
	if err := WorkReload(ctx, reg, r1.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "respawn new", term.took(), []string{"respawn fake:1rr env=[A=1 CODEX_THREAD_ID= CROSSCHAT_CHAT=" + fresh + " CROSSCHAT_ENV=A CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] /opt/claude --session-id " + fresh + " -n r1 --model opus"})
	// The name goes with the pane: every by-name call reaches the chat that runs.
	old, err := reg.Get(ctx, r1.ChatID)
	expect(t, "old after --new", fmt.Sprint(old.State, " ", old.EndReason, " ", old.Name, " ", err), "ended replaced r1 (before --new) <nil>")
	n, err := reg.Get(ctx, fresh)
	expect(t, "new after --new", fmt.Sprint(n.Hosting, " ", n.Terminal, " ", n.State, " ", n.Name, " ", err), "pane fake:1rrr idle r1 <nil>")
}

// Every then message runs as a turn of its own, in order, and --hide takes the
// chat left behind off ls.
func TestReloadQueuesEveryThenAndHidesTheOldChat(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{screen: emptyInput}
	workers := withFakes(t, term)
	mail := func(chatID string) string {
		t.Helper()
		var out []string
		for id := int64(1); ; id++ {
			m, err := reg.Message(ctx, id)
			if err != nil {
				return strings.Join(out, "; ")
			}
			if m.ToChat == chatID {
				out = append(out, fmt.Sprintf("%d %s after %d delivered %v", m.ID, m.Body, m.AfterID, m.DeliveredAt != 0))
			}
		}
	}
	if _, err := run(t, reg, nil, "new", `{"name":"r2","directory":"/work/r","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	old := byName(t, reg, "r2")
	res, err := run(t, reg, nil, "reload", `{"chat":"r2","new":true,"hide":true,"then":["one","two","three"]}`)
	if err != nil {
		t.Fatal(err)
	}
	fresh := res.Data.(launchData).ChatID
	expect(t, "worker", *workers, []string{"reload --chat " + old.ChatID + " --ordered"})
	term.took()
	if err := WorkReload(ctx, reg, old.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "respawn", term.took(), []string{"respawn fake:1 env=[CODEX_THREAD_ID= CROSSCHAT_CHAT=" + fresh + " CROSSCHAT_ENV= CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] /opt/claude --session-id " + fresh + " -n r2 -- one"})
	expect(t, "mail", mail(fresh), "1 one after 0 delivered true; 2 two after 1 delivered false; 3 three after 2 delivered false")
	old = byName(t, reg, "r2 (before --new)")
	expect(t, "the old chat", []any{old.State, old.EndReason, old.KilledAt == old.EndedAt && old.EndedAt != 0}, []any{"ended", "replaced", true})

	// a headless chat takes them all as mail, and without hide the old chat stays listed
	if _, err := run(t, reg, nil, "new", `{"name":"r3","directory":"/work/r","terminal":"none"}`); err != nil {
		t.Fatal(err)
	}
	if res, err = run(t, reg, nil, "reload", `{"chat":"r3","new":true,"then":["four","five"]}`); err != nil {
		t.Fatal(err)
	}
	expect(t, "headless mail", mail(res.Data.(launchData).ChatID), "4 four after 0 delivered false; 5 five after 4 delivered false")
	expect(t, "the old headless chat stays listed", byName(t, reg, "r3 (before --new)").KilledAt, 0)
}

func TestNewWaitsForTheFirstAnswer(t *testing.T) {
	ctx := context.Background()
	followed := filepath.Join(t.TempDir(), "followed.jsonl")
	user := func(text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}],"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"provenance":{"type":"user"}}]}}}` + "\n"
	}
	said := func(text string) string {
		return `{"type":"event_msg","timestamp":"2026-01-02T03:04:08Z","payload":{"type":"task_complete","last_agent_message":"` + text + `"}}` + "\n"
	}
	if err := os.WriteFile(followed, []byte(user("hi")+said("hello")+user("more")+said("READY")), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, row := range []struct {
		name    string
		events  []registry.Event // what the new process reports, in order
		screen  string
		dialog  string
		text    string
		outcome string
		err     error
	}{
		{"answered", []registry.Event{{Kind: registry.Start}, {Kind: registry.Prompt, Prompt: "hi"}, {Kind: registry.Stop, Answer: "hello"}}, "", "", "hello", "answered", nil},
		{"a person's prompt follows", []registry.Event{{Kind: registry.Start, TranscriptPath: followed}, {Kind: registry.Prompt, Prompt: "hi"}, {Kind: registry.Stop, Answer: "hello"}, {Kind: registry.Prompt, Prompt: "more"}, {Kind: registry.Stop, Answer: "READY"}}, "", "", "hello", "answered", nil},
		{"turn error", []registry.Event{{Kind: registry.Start}, {Kind: registry.Refresh, Error: "overloaded"}}, "", "", "", "turn_error", ErrAskTurnFailed},
		{"still working", []registry.Event{{Kind: registry.Start}, {Kind: registry.Prompt, Prompt: "hi"}}, "", "", "", "timeout", ErrAskTimeout},
		{"held before its session begins", nil, "", "", "", "undelivered", ErrAskUndelivered},
		{"held by a dialog", nil, "› old\n──────\n Do you trust the contents of this directory?\n\n› 1. Yes, continue\n  2. No, quit\n", "Do you trust the contents of this directory?\n› 1. Yes, continue\n2. No, quit", "", "undelivered", ErrAskUndelivered},
		{"ended", []registry.Event{{Kind: registry.Start}, {Kind: registry.End, Source: "exit"}}, "", "", "", "ended", ErrNotRunning},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, _ := fleet(t)
			withFakes(t, &fakeTerminal{screen: row.screen, spawned: func(chatID string) {
				for n, e := range row.events {
					e.Engine, e.SessionID, e.ChatID = "codex", fmt.Sprintf("s-new-%d", i), chatID
					e.At = time.Now().Add(time.Duration(n) * time.Millisecond)
					if _, err := reg.Record(ctx, e); err != nil {
						t.Error(err)
					}
				}
			}})
			res, err := run(t, reg, nil, "new", `{"engine":"codex","name":"n1","directory":"/work/n","bin":"/opt/codex","prompt":"hi","wait":1,"settle":0}`)
			d := res.Data.(launchData)
			c := byName(t, reg, "n1")
			// A chat that already ended when the launch is reported carries its suffix.
			if !errors.Is(err, row.err) || d.turnData == nil || d.Outcome != row.outcome || res.Text != row.text || d.Address != "n1" && !(row.name == "ended" && d.Address == "n1#"+c.ChatID[:4]) || d.ChatID != c.ChatID {
				t.Fatalf("new --wait = %q, %+v, %+v, %v; want %q, outcome %s, %v", res.Text, d, d.turnData, err, row.text, row.outcome, row.err)
			}
			if d.Error != row.dialog && row.err == ErrAskUndelivered {
				t.Errorf("error field = %q; want the dialog %q", d.Error, row.dialog)
			}
			if row.dialog != "" && !strings.Contains(err.Error(), "a dialog holds it: "+row.dialog) {
				t.Errorf("error = %v; want it to name the dialog", err)
			}
			var partial *PartialError
			if row.err != nil && (!errors.As(err, &partial) || partial.Text != `started "`+d.Address+`" (`+c.ChatID+`) in fake:1`) {
				t.Errorf("the failure's text = %v; want the line naming the started chat", partial)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// The finisher waits while the chat works and leaves it when unkilled.
func TestFinisherYieldsToUnkill(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{}
	withFakes(t, term)
	if _, err := run(t, reg, nil, "new", `{"name":"f1","directory":"/work/f","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	f1 := byName(t, reg, "f1")
	if _, err := run(t, reg, nil, "kill", `{"chat":"f1"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, reg, nil, "unkill", `{"chat":"f1"}`); err != nil {
		t.Fatal(err)
	}
	if err := WorkFinish(ctx, reg, f1.ChatID, false); err != nil {
		t.Fatal(err)
	}
	c := byName(t, reg, "f1")
	expect(t, "unkilled", []any{c.State, c.KillAt}, []any{"idle", 0})
	if calls := term.took(); slices.Contains(calls, "close fake:1") {
		t.Errorf("unkilled chat's window closed: %v", calls)
	}
}

// A pane goes by itself once its process exited, also between the look and the close.
func TestStopOfAPaneThatGoesBeforeItsClose(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	gone := errors.New("no server running")
	for _, row := range []struct {
		name   string
		closes func(*fakeTerminal) error
		want   string // "{id}" is the chat's id
	}{
		{"the pane went", func(f *fakeTerminal) error { f.dead = true; return gone }, ""},
		{"the pane stayed", func(*fakeTerminal) error { return gone }, "stop chat {id}: close its terminal: no server running"},
		{"the terminal cannot be asked", func(f *fakeTerminal) error { f.dead, f.unsure = true, errors.New("no answer"); return gone }, "stop chat {id}: close its terminal: no server running\nno answer"},
	} {
		t.Run(row.name, func(t *testing.T) {
			withFakes(t, &fakeTerminal{closes: row.closes})
			c, err := reg.Mint(ctx, registry.Chat{Engine: "claude", Terminal: "fake:1"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = stopChat(ctx, reg, c, "ended", 100*time.Millisecond)
			got := ""
			if err != nil {
				got = err.Error()
			}
			expect(t, "stopChat", got, strings.ReplaceAll(row.want, "{id}", c.ChatID))
		})
	}
}

func TestStopLeavesAProcessSharedWithAnotherRunningChat(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := exec.Command("sleep", "60")
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { host.Wait(); close(exited) }() // reaps the process, so a stopped one is gone, not a zombie
	defer func() { host.Process.Kill(); <-exited }()
	start, err := proc.Start(host.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	var chats []registry.Chat
	for _, s := range []string{"ses_a", "ses_b"} {
		c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "opencode", SessionID: s, Source: "startup", HostPID: host.Process.Pid, HostStart: start})
		if err != nil {
			t.Fatal(err)
		}
		chats = append(chats, c)
	}
	ended, err := stopChat(ctx, reg, chats[0], "ended", 100*time.Millisecond)
	if err != nil || ended.State != registry.StateEnded || ended.EndReason != "ended" {
		t.Fatalf("stopChat of one of two chats = %+v, %v; want it ended with reason ended", ended, err)
	}
	if !proc.Alive(host.Process.Pid, start) {
		t.Fatalf("host process %d is gone after stopping one of two chats; want it up", host.Process.Pid)
	}
	if other, err := reg.Get(ctx, chats[1].ChatID); err != nil || other.State == registry.StateEnded {
		t.Fatalf("the other chat = %+v, %v; want it still running", other, err)
	}
	// The last chat of the process takes the process with it.
	if _, err := stopChat(ctx, reg, chats[1], "ended", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("host process %d is up after stopping its last chat; want it gone", host.Process.Pid)
	}
}

// omp may show another chat than the one to stop: its process is then not that chat's to signal.
func TestStopSignalsNoOmpThatShowsAnotherSession(t *testing.T) {
	for _, row := range []struct {
		name    string
		refusal error
		stopped bool
	}{
		{"another session", fmt.Errorf("do 1 into session s-omp: %w: omp shows session s-b, not s-omp", engine.ErrOtherSession), false},
		{"no route", &engine.ErrNoRoute{Engine: "omp", What: "run ", Why: "omp has no exit to ask for in json mode"}, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("CROSSCHAT_STATE", t.TempDir())
			path, err := paths.Database() // where an engine's op is asked
			if err != nil {
				t.Fatal(err)
			}
			reg, err := registry.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer reg.Close()
			host := exec.Command("sleep", "60")
			if err := host.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() { host.Wait(); close(exited) }()
			defer func() { host.Process.Kill(); <-exited }()
			start, err := proc.Start(host.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "omp", SessionID: "s-omp", Source: "startup", HostPID: host.Process.Pid, HostStart: start})
			if err != nil {
				t.Fatal(err)
			}
			answered := make(chan error, 1)
			go func() { // the chat's waker
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
					if ops, err := reg.ClaimOps(ctx, []string{c.ChatID}); err != nil || len(ops) > 0 {
						if err == nil {
							err = reg.FinishOp(ctx, ops[0].ID, row.refusal)
						}
						answered <- err
						return
					}
				}
				answered <- errors.New("no op was asked")
			}()
			_, err = stopChat(ctx, reg, c, "killed", 2*time.Second)
			if aerr := <-answered; aerr != nil {
				t.Fatal(aerr)
			}
			now, gerr := reg.Get(ctx, c.ChatID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if row.stopped {
				if err != nil || proc.Alive(host.Process.Pid, start) || now.Running() {
					t.Errorf("stopChat = %v, chat %s; want the process gone and the chat ended", err, now.State)
				}
				return
			}
			time.Sleep(100 * time.Millisecond) // a signal sent would have ended it by now
			if err == nil || !strings.Contains(err.Error(), "omp shows session s-b") || !proc.Alive(host.Process.Pid, start) || !now.Running() {
				t.Errorf("stopChat = %v, process alive %v, chat %s; want an error and both left running", err, proc.Alive(host.Process.Pid, start), now.State)
			}
		})
	}
}

// What an engine refuses for its arguments leaves nothing behind, in a terminal and without one.
func TestARefusedArgumentRecordsNothing(t *testing.T) {
	const want = "omp cannot start with --system-prompt: "
	for _, where := range []string{"none", "auto"} {
		reg, _ := fleet(t)
		ctx := context.Background()
		term := &fakeTerminal{}
		workers := withFakes(t, term)
		if _, err := run(t, reg, nil, "new", `{"engine":"omp","name":"m1","directory":"/work/m","terminal":"none","args":["--no-lsp"]}`); err != nil {
			t.Fatal(err)
		}
		m1 := byName(t, reg, "m1")
		if where == "auto" { // a chat of a running process in a pane
			start, err := proc.Start(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			pane, ref := registry.HostingPane, "fake:9"
			if _, err := reg.Set(ctx, m1.ChatID, registry.Patch{Hosting: &pane, Terminal: &ref, Host: &proc.Process{PID: os.Getpid(), Start: start}}); err != nil {
				t.Fatal(err)
			}
			m1 = byName(t, reg, "m1")
		}
		running := func() int {
			chats, err := reg.Running(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return len(chats)
		}
		before := running()
		for _, row := range [][2]string{
			{"new", `{"engine":"omp","name":"m2","directory":"/work/m","terminal":"` + where + `","prompt":"hi","args":["--system-prompt","x"]}`},
			{"branch", `{"chat":"m1","name":"m2","terminal":"` + where + `","prompt":"hi","args":["--system-prompt=x"]}`},
			{"reload", `{"chat":"m1","force":true,"args":["--system-prompt","x"]}`},
			{"reload", `{"chat":"m1","force":true,"new":true,"args":["--system-prompt","x"]}`},
		} {
			if _, err := run(t, reg, nil, row[0], row[1]); err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%s %s (terminal %s) = %v; want %q", row[0], row[1], where, err, want)
			}
		}
		expect(t, "running chats after the refusals (terminal "+where+")", running(), before)
		expect(t, "launch after the refusals (terminal "+where+")", byName(t, reg, "m1").Launch, m1.Launch)
		_, pending, err := reg.PendingReload(ctx, m1.ChatID)
		expect(t, "restart after the refusals (terminal "+where+")", []any{pending, err, *workers}, []any{false, nil, []string(nil)})
	}
}

// omp's model has no crosschat tool: the message of a headless turn names a command the turn's shell finds.
func TestAHeadlessOmpTurnIsToldTheCommandToAnswerWith(t *testing.T) {
	reg, chats := fleet(t)
	withFakes(t, nil)
	previous := engine.Self
	t.Cleanup(func() { engine.Self = previous })
	engine.Self = "/opt/crosschat"
	dir := t.TempDir()
	bin, argv := filepath.Join(dir, "omp"), filepath.Join(dir, "argv")
	script := "#!/bin/sh\nprintf '%s' \"$*\" > '" + argv + "'\n" + `echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}}'` + "\n"
	if err := testjail.WriteExecutable(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	alpha := chats["alpha"]
	if _, err := run(t, reg, &alpha, "new", `{"engine":"omp","name":"m1","directory":"`+dir+`","terminal":"none","bin":"`+bin+`","env":{"PATH":"/usr/bin:/bin"},"prompt":"do it"}`); err != nil {
		t.Fatal(err)
	}
	m1 := byName(t, reg, "m1")
	if err := WorkTurn(context.Background(), reg, m1.ChatID); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(argv)
	if want := `To answer, run: /opt/crosschat call alpha "your answer"`; err != nil || !strings.HasSuffix(string(got), want) {
		t.Errorf("the turn ran with %q, %v; want it to end with %q", got, err, want)
	}
}

func TestOpenAndSwitchTakeTheNamedTerminal(t *testing.T) {
	reg, _ := fleet(t)
	term := &fakeTerminal{}
	withFakes(t, term)
	var picked []string
	terminalPick = func(name string) (terminal.Backend, error) {
		picked = append(picked, name)
		if name == "herdr" {
			return nil, errors.New("terminal herdr: no server")
		}
		return term, nil
	}
	if _, err := run(t, reg, nil, "new", `{"name":"o1","directory":"/work/o","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, reg, nil, "end", `{"chat":"o1"}`); err != nil {
		t.Fatal(err)
	}
	term.took()
	for _, row := range []struct {
		tool, args, err string
		picked          []string
	}{
		{"open", `{"chat":"o1","terminal":"herdr"}`, "terminal herdr: no server", []string{"herdr"}},
		{"switch", `{"chat":"o1","terminal":"herdr"}`, "terminal herdr: no server", []string{"herdr"}},
		{"open", `{"chat":"o1","terminal":"none"}`, `open: terminal "none": want auto, tmux or herdr`, nil},
		{"switch", `{"chat":"o1","terminal":"screen"}`, `switch: terminal "screen": want auto, tmux or herdr`, nil},
		{"open", `{"chat":"o1","terminal":"tmux","in_place":true}`, "open: --here runs the chat in this terminal: give --here or --terminal, not both", nil},
	} {
		picked = nil
		_, err := run(t, reg, nil, row.tool, row.args)
		if err == nil || err.Error() != row.err {
			t.Errorf("%s %s = %v; want %q", row.tool, row.args, err, row.err)
		}
		expect(t, row.tool+" "+row.args+" picked", picked, row.picked)
		expect(t, row.tool+" "+row.args+" calls", term.took(), []string(nil))
	}
	for _, row := range []struct{ tool, args, picked string }{
		{"open", `{"chat":"o1","terminal":"tmux"}`, "tmux"},
		{"switch", `{"chat":"o1","terminal":"auto"}`, "auto"},
	} {
		picked = nil
		if _, err := run(t, reg, nil, row.tool, row.args); err != nil {
			t.Fatalf("%s %s: %v", row.tool, row.args, err)
		}
		expect(t, row.tool+" "+row.args+" picked", strings.Join(picked, " "), row.picked)
		term.took()
	}
}

// A detached open starts or finds the chat and moves no terminal to it.
func TestADetachedOpenShowsTheChatToNobody(t *testing.T) {
	reg, _ := fleet(t)
	term := &fakeTerminal{}
	withFakes(t, term)
	if _, err := run(t, reg, nil, "new", `{"name":"d1","directory":"/work/d","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		args, want string
	}{
		{`{"chat":"d1"}`, `from "fake:caller"`},
		{`{"chat":"d1","detached":true}`, `from ""`},
	} {
		term.took()
		if _, err := run(t, reg, nil, "open", row.args); err != nil {
			t.Fatal(err)
		}
		if calls := term.took(); len(calls) != 1 || !strings.HasSuffix(calls[0], row.want) {
			t.Errorf("open %s = %q; want one show ending %q", row.args, calls, row.want)
		}
	}
}

// An open answers before the chat's session has reported, and until then the
// chat still counts as ended.
func TestAVerbRightBehindAnOpenTakesTheChatAsRunning(t *testing.T) {
	for _, row := range []struct {
		tool, args, want string
	}{
		{"end", `{"chat":"q1"}`, `ended "q1"`},
		{"kill", `{"chat":"q1"}`, `"q1"`},
		{"open", `{"chat":"q1"}`, `opened "q1"`},
		{"reload", `{"chat":"q1","force":true}`, `reloading "q1"`},
	} {
		t.Run(row.tool, func(t *testing.T) {
			reg, _ := fleet(t)
			term := &fakeTerminal{}
			withFakes(t, term)
			if _, err := run(t, reg, nil, "new", `{"name":"q1","directory":"/work/q","bin":"/opt/claude"}`); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"end", "open"} {
				if _, err := run(t, reg, nil, tool, `{"chat":"q1"}`); err != nil {
					t.Fatal(err)
				}
			}
			q1 := byName(t, reg, "q1")
			if q1.Running() {
				t.Fatalf("an open whose session said nothing yet = %+v; want it ended still", q1)
			}
			term.took()
			term.looked = func() {
				term.looked = nil
				if _, err := reg.Record(context.Background(), registry.Event{Kind: registry.Start, Source: "resume", Engine: "claude", SessionID: "s-q1", ChatID: q1.ChatID, Terminal: q1.Terminal}); err != nil {
					t.Error(err)
				}
			}
			res, err := run(t, reg, nil, row.tool, row.args)
			if err != nil || !strings.Contains(res.Text, row.want) || strings.Contains(res.Text, "had ended") {
				t.Errorf("%s = %q, %v; want it to act on the running chat: %q", row.tool, res.Text, err, row.want)
			}
			for _, call := range term.took() {
				if strings.HasPrefix(call, "spawn") {
					t.Errorf("%s started the chat a second time: %s", row.tool, call)
				}
			}
		})
	}
}

func TestAVerbBehindAnOpenThatDiedSaysSo(t *testing.T) {
	reg, _ := fleet(t)
	term := &fakeTerminal{}
	withFakes(t, term)
	if _, err := run(t, reg, nil, "new", `{"name":"q2","directory":"/work/q","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"end", "open"} {
		if _, err := run(t, reg, nil, tool, `{"chat":"q2"}`); err != nil {
			t.Fatal(err)
		}
	}
	term.dead = true
	if _, err := run(t, reg, nil, "end", `{"chat":"q2"}`); !errors.Is(err, ErrNotRunning) {
		t.Errorf("end = %v; want ErrNotRunning", err)
	}
}

// A chat whose terminal went before its engine began a session is ended by the next look at it, and end and kill
// say so; one whose terminal stands, or cannot be asked, is still a running chat to them.
func TestAChatThatDiedBeforeItsSessionIsEnded(t *testing.T) {
	const pending = `kill pending: "w1" (%s) stops when its turn ends; unkill cancels it`
	for _, row := range []struct {
		name, tool   string
		dead         bool
		unsure       error
		text, reason string // reason "" for a chat still running
		killed       bool
	}{
		{name: "ls", tool: "ls", dead: true, text: "no chats", reason: "lost"},
		{name: "end", tool: "end", dead: true, text: `ended "w1" (%s): its terminal went before it began a session`, reason: "lost"},
		{name: "kill", tool: "kill", dead: true, text: `"w1" (%s) had ended; ls lists it no more, unkill brings it back`, reason: "lost", killed: true},
		{name: "end of a chat held at a screen", tool: "end", text: `ended "w1" (%s)`, reason: "ended"},
		{name: "kill of a chat held at a screen", tool: "kill", text: pending},
		{name: "kill behind a terminal that does not answer", tool: "kill", dead: true, unsure: errors.New("no answer"), text: pending},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, err := registry.Open(context.Background(), filepath.Join(t.TempDir(), "crosschat.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer reg.Close()
			term := &fakeTerminal{}
			withFakes(t, term)
			if _, err := run(t, reg, nil, "new", `{"name":"w1","directory":"/work/q","bin":"/opt/claude"}`); err != nil {
				t.Fatal(err)
			}
			id := byName(t, reg, "w1").ChatID
			term.dead, term.unsure = row.dead, row.unsure
			args := `{"chat":"w1"}`
			if row.tool == "ls" {
				args = `{}`
			}
			res, err := run(t, reg, nil, row.tool, args)
			if err != nil {
				t.Fatal(err)
			}
			expect(t, "text", res.Text, strings.ReplaceAll(row.text, "%s", id))
			c, err := reg.Get(context.Background(), id)
			if err != nil || c.EndReason != row.reason || c.Running() != (row.reason == "") || (c.KilledAt != 0) != row.killed {
				t.Errorf("chat = %s %q killed at %d, %v; want reason %q, killed %v", c.State, c.EndReason, c.KilledAt, err, row.reason, row.killed)
			}
		})
	}
}

// A pane being replaced is gone for a moment, and so is its process: the chat, waiting at its first screen or
// known by its process, is not ended by a look right then.
func TestReloadKeepsTheChatAReaderLooksAtMidway(t *testing.T) {
	gone := proc.Process{PID: 1 << 30, Start: "1"} // no process holds it
	for _, row := range []struct {
		name     string
		hosted   bool
		fails    error
		terminal string
		host     int
	}{
		{name: "replaced", terminal: "fake:1r"},
		{name: "not replaced", fails: errors.New("no room"), terminal: "fake:1"},
		{name: "process known, replaced", hosted: true, terminal: "fake:1r"},
		{name: "process known, not replaced", hosted: true, fails: errors.New("no room"), terminal: "fake:1", host: gone.PID},
	} {
		t.Run(row.name, func(t *testing.T) {
			reg, _ := fleet(t)
			ctx := context.Background()
			term := &fakeTerminal{}
			withFakes(t, term)
			if _, err := run(t, reg, nil, "new", `{"name":"w1","directory":"/work/q","bin":"/opt/claude"}`); err != nil {
				t.Fatal(err)
			}
			if _, err := run(t, reg, nil, "reload", `{"chat":"w1","force":true}`); err != nil {
				t.Fatal(err)
			}
			if row.hosted {
				if _, err := reg.Set(ctx, byName(t, reg, "w1").ChatID, registry.Patch{Host: &gone}); err != nil {
					t.Fatal(err)
				}
			}
			looked := false
			term.respawn = func() error {
				looked, term.dead = true, true
				err := reg.Reap(ctx)
				term.dead = false
				return errors.Join(err, row.fails)
			}
			if err := WorkReload(ctx, reg, byName(t, reg, "w1").ChatID); !errors.Is(err, row.fails) {
				t.Fatal(err)
			}
			if c := byName(t, reg, "w1"); !looked || c.State != "idle" || c.Terminal != row.terminal || c.HostPID != row.host {
				t.Errorf("w1 after the reload = %s in %q on %d, looked %v; want idle in %q on %d",
					c.State, c.Terminal, c.HostPID, looked, row.terminal, row.host)
			}
		})
	}
}

// A caller that gives up once the pane is replaced loses no then message.
func TestReloadCancelledAfterTheRespawnKeepsEveryThen(t *testing.T) {
	reg, _ := fleet(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	term := &fakeTerminal{}
	withFakes(t, term)
	if _, err := run(t, reg, nil, "new", `{"name":"w1","directory":"/work/q","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	id := byName(t, reg, "w1").ChatID
	if _, err := run(t, reg, nil, "reload", `{"chat":"w1","force":true,"then":["one","two","three"]}`); err != nil {
		t.Fatal(err)
	}
	term.respawn = func() error {
		cancel()
		return nil
	}
	if err := WorkReload(ctx, reg, id); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for n := int64(1); ; n++ {
		m, err := reg.Message(context.Background(), n)
		if err != nil {
			break
		}
		bodies = append(bodies, m.Body)
	}
	expect(t, "mail", strings.Join(bodies, ","), "one,two,three")
}

// cancelling is a terminal whose spawn is cut short by the caller.
type cancelling struct {
	*fakeTerminal
	cancel context.CancelFunc
}

func (c cancelling) Spawn(ctx context.Context, _ terminal.Command, _, _ string) (terminal.Ref, error) {
	c.cancel()
	return "", ctx.Err()
}

func TestAStartItsCallerCancelsLeavesNoRunningChat(t *testing.T) {
	reg, _ := fleet(t)
	withFakes(t, &fakeTerminal{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	terminalPick = func(string) (terminal.Backend, error) { return cancelling{&fakeTerminal{}, cancel}, nil }
	if _, err := Run(ctx, reg, nil, "new", json.RawMessage(`{"name":"w1","directory":"/work/q","bin":"/opt/claude"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("new = %v; want the cancel", err)
	}
	if c := byName(t, reg, "w1"); c.State != "ended" || c.EndReason != "failed" {
		t.Errorf("w1 = %s %q; want ended failed", c.State, c.EndReason)
	}
}

func TestReloadBinIsStoredAndUsed(t *testing.T) {
	reg, _ := fleet(t)
	term := &fakeTerminal{}
	workers := withFakes(t, term)
	if _, err := run(t, reg, nil, "new", `{"name":"b1","directory":"/work/b","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, reg, nil, "end", `{"chat":"b1"}`); err != nil {
		t.Fatal(err)
	}
	b1 := byName(t, reg, "b1")
	term.took()
	res, err := run(t, reg, nil, "reload", `{"chat":"`+b1.ChatID+`","bin":"/opt/next"}`)
	expect(t, "reload of an ended chat", fmt.Sprint(res.Text, err), `reloaded "b1" (`+b1.ChatID+`) in fake:1<nil>`)
	expect(t, "it starts nothing", []any{*workers, term.took()}, []any{[]string(nil), []string(nil)})
	if _, err := run(t, reg, nil, "open", `{"chat":"`+b1.ChatID+`"}`); err != nil {
		t.Fatal(err)
	}
	expect(t, "open after reload --bin", term.took()[0], "spawn fake:2 title=b1 space= dir=/work/b env=[CODEX_THREAD_ID= CROSSCHAT_CHAT="+b1.ChatID+" CROSSCHAT_ENV= CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] /opt/next --session-id "+b1.ChatID+" -n b1")

	// --directory moves the folder the chat is next started in, for one whose folder is gone.
	moved := t.TempDir()
	file := filepath.Join(moved, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ dir, err string }{
		{"/no/such/folder", "reload: directory: stat /no/such/folder: no such file or directory"},
		{file, "reload: directory " + file + " is not a folder"},
	} {
		if _, err := run(t, reg, nil, "reload", `{"chat":"`+b1.ChatID+`","directory":"`+row.dir+`"}`); err == nil || err.Error() != row.err {
			t.Errorf("reload into %s = %v; want %q", row.dir, err, row.err)
		}
	}
	if _, err := run(t, reg, nil, "reload", `{"chat":"`+b1.ChatID+`","directory":"`+moved+`"}`); err != nil {
		t.Fatal(err)
	}
	term.took()
	if _, err := run(t, reg, nil, "open", `{"chat":"`+b1.ChatID+`"}`); err != nil {
		t.Fatal(err)
	}
	expect(t, "open after reload --directory", term.took()[0], "spawn fake:3 title=b1 space= dir="+moved+" env=[CODEX_THREAD_ID= CROSSCHAT_CHAT="+b1.ChatID+" CROSSCHAT_ENV= CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] /opt/next --session-id "+b1.ChatID+" -n b1")

	// An engine that retunes in place cannot swap its binary that way: the pane restarts.
	if _, err := run(t, reg, nil, "new", `{"engine":"opencode","name":"b2","directory":"/work/b","bin":"/opt/oc"}`); err != nil {
		t.Fatal(err)
	}
	b2 := byName(t, reg, "b2")
	*workers = nil
	res, err = run(t, reg, nil, "reload", `{"chat":"b2","model":"p/n","then":["one","two"]}`)
	expect(t, "reload in place", fmt.Sprint(res.Text, err), `retuned "b2" (`+b2.ChatID+`) in fake:4<nil>`)
	expect(t, "nothing restarts", *workers, []string(nil))
	first, err := reg.Claim(context.Background(), b2.ChatID, registry.ByWake)
	if err != nil || len(first) != 1 {
		t.Fatalf("mail after a reload in place = %d messages, %v; want 1, the second held", len(first), err)
	}
	expect(t, "its first then", first[0].Body, "one")
	if _, err := run(t, reg, nil, "reload", `{"chat":"b2","model":"p/m","bin":"/opt/oc2","force":true}`); err != nil {
		t.Fatal(err)
	}
	expect(t, "reload worker", *workers, []string{"reload --chat " + b2.ChatID + " --ordered"})
	order, _, err := reg.PendingReload(context.Background(), b2.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := launch.Decode(order.Launch)
	expect(t, "stored binary", fmt.Sprint(spec.Bin, err), "/opt/oc2<nil>")
	// With a restart waiting, a retune it would undo joins the restart instead.
	res, err = run(t, reg, nil, "reload", `{"chat":"b2","model":"p/k","force":true}`)
	expect(t, "reload over a waiting restart", fmt.Sprint(res.Text, err), `reloading "b2" (`+b2.ChatID+`) in fake:4<nil>`)
}

func TestBranchTakesALaunchLineOfItsOwn(t *testing.T) {
	reg, chats := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{}
	withFakes(t, term)
	alpha := chats["alpha"] // adopted: it has no launch spec
	inherited := launch.Spec{Bin: "/opt/claude", Args: []string{"--a"}, Env: map[string]string{"K": "V", "L": "W"}}.Encode()
	for i, row := range []struct {
		name, args, source string
		env, argv, tail    string
		home               string
		spec               launch.Spec
	}{
		{"f1", `,"bin":"/opt/fork","env":{"CLAUDE_CONFIG_DIR":"/h","K":"V"},"args":["--x","y"]`, "", "CLAUDE_CONFIG_DIR=/h CODEX_THREAD_ID= CROSSCHAT_CHAT=%s CROSSCHAT_ENV=CLAUDE_CONFIG_DIR,K CROSSCHAT_SESSION= K=V PI_SESSION_FILE= PI_SESSION_ID=", "/opt/fork", " --x y", "/h",
			launch.Spec{Bin: "/opt/fork", Args: []string{"--x", "y"}, Env: map[string]string{"CLAUDE_CONFIG_DIR": "/h", "K": "V"}, Dir: "/work/one"}},
		{"f2", `,"env":{"K":"2"}`, inherited, "CODEX_THREAD_ID= CROSSCHAT_CHAT=%s CROSSCHAT_ENV=K,L CROSSCHAT_SESSION= K=2 L=W PI_SESSION_FILE= PI_SESSION_ID=", "/opt/claude", " --a", "",
			launch.Spec{Bin: "/opt/claude", Args: []string{"--a"}, Env: map[string]string{"K": "2", "L": "W"}, Dir: "/work/one"}},
		{"f3", ``, inherited, "CODEX_THREAD_ID= CROSSCHAT_CHAT=%s CROSSCHAT_ENV=K,L CROSSCHAT_SESSION= K=V L=W PI_SESSION_FILE= PI_SESSION_ID=", "/opt/claude", " --a", "",
			launch.Spec{Bin: "/opt/claude", Args: []string{"--a"}, Env: map[string]string{"K": "V", "L": "W"}, Dir: "/work/one"}},
	} {
		if _, err := reg.Set(ctx, alpha.ChatID, registry.Patch{Launch: &row.source}); err != nil {
			t.Fatal(err)
		}
		if _, err := run(t, reg, nil, "branch", `{"chat":"`+alpha.ChatID+`","name":"`+row.name+`"`+row.args+`}`); err != nil {
			t.Fatalf("%s: %v", row.name, err)
		}
		c := byName(t, reg, row.name)
		expect(t, row.name+" spawn", term.took()[0], fmt.Sprintf("spawn fake:%d title=%s space= dir=/work/one env=[%s] %s --resume s-alpha --fork-session --session-id %s -n %s --model m1%s",
			i+1, row.name, fmt.Sprintf(row.env, c.ChatID), row.argv, c.ChatID, row.name, row.tail))
		spec, err := launch.Decode(c.Launch)
		expect(t, row.name+" stored spec", []any{spec, err}, []any{row.spec, nil})
		expect(t, row.name+" home", c.Home, row.home)
	}
}

func TestScreenResultsNameTheChatAndItsTerminal(t *testing.T) {
	reg, _ := fleet(t)
	withFakes(t, &fakeTerminal{})
	if _, err := run(t, reg, nil, "new", `{"name":"s1","directory":"/work/s","bin":"/opt/claude"}`); err != nil {
		t.Fatal(err)
	}
	id := byName(t, reg, "s1").ChatID
	for _, row := range []struct {
		tool, args string
		want       map[string]any
	}{
		{"capture", `{"chat":"s1"}`, map[string]any{"chat_id": id, "address": "s1", "terminal": "fake:1", "screen": "screen of fake:1"}},
		{"keys", `{"chat":"s1","keys":["Enter"]}`, map[string]any{"chat_id": id, "address": "s1", "terminal": "fake:1", "keys": 1}},
		{"keys", `{"chat":"s1","keys":["Enter"],"capture":true}`, map[string]any{"chat_id": id, "address": "s1", "terminal": "fake:1", "screen": "screen of fake:1"}},
	} {
		res, err := run(t, reg, nil, row.tool, row.args)
		if err != nil {
			t.Fatalf("%s %s: %v", row.tool, row.args, err)
		}
		expect(t, row.tool+" "+row.args+" data", res.Data, row.want)
	}
}

// A terminal that cannot say whether it holds the chat is left open, and the
// stop says so; the chat stays listed, not hidden.
func TestStopSaysWhichTerminalItCouldNotCheck(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{unsure: errors.New("no answer")}
	withFakes(t, term)
	c, err := reg.Mint(ctx, registry.Chat{Engine: "claude", Terminal: "fake:1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stopChat(ctx, reg, c, "killed", 100*time.Millisecond)
	expect(t, "stopChat", errText(err), "stopped chat "+c.ChatID+", but its terminal fake:1 could not be checked and is left open: no answer")
	if c, err = reg.Get(ctx, c.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "the chat", []any{c.State, c.EndReason, c.KilledAt}, []any{"ended", "ended", 0})
	expect(t, "terminal calls", term.took(), []string(nil))
}

// A chat opened between a kill's look and its hide is killed as a running one.
func TestKillOfAChatOpenedMeanwhileStopsIt(t *testing.T) {
	reg, _ := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{dead: true}
	workers := withFakes(t, term)
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "raced", Name: "raced", NameSource: "user", Terminal: "fake:1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: "raced", Source: "exit"}); err != nil {
		t.Fatal(err)
	}
	term.looked = func() {
		term.looked = nil
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "raced", Source: "resume"}); err != nil {
			t.Error(err)
		}
	}
	res, err := run(t, reg, nil, "kill", `{"chat":"raced"}`)
	if err != nil {
		t.Fatal(err)
	}
	if c, err = reg.Get(ctx, c.ChatID); err != nil {
		t.Fatal(err)
	}
	expect(t, "kill", []any{res.Data.(stopData).Outcome, c.State, c.KilledAt, c.KillAt > 0}, []any{"pending", "idle", 0, true})
	expect(t, "workers", *workers, []string{"finish --chat " + c.ChatID})
}

// Keys that reached the terminal are reported as sent, whatever fails after.
func TestKeysSaysTheyWereSentWhenTheScreenCannotBeRead(t *testing.T) {
	reg, chats := fleet(t)
	term := &fakeTerminal{noLook: errors.New("screen gone")}
	withFakes(t, term)
	at := "fake:1"
	if _, err := reg.Set(context.Background(), chats["alpha"].ChatID, registry.Patch{Terminal: &at}); err != nil {
		t.Fatal(err)
	}
	_, err := run(t, reg, nil, "keys", `{"chat":"alpha","keys":["Enter"],"capture":true}`)
	expect(t, "keys", errText(err), "keys: sent 1 key(s) to "+chats["alpha"].ChatID+", but its screen could not be read; do not send them again: screen gone")
	expect(t, "terminal calls", term.took(), []string{"keys fake:1 [Enter] literal=false pause=0s", fmt.Sprintf("capture fake:1 %d", terminal.Visible)})
}

// A reload whose worker does not start leaves the chat's record as it was.
func TestReloadThatStartsNoWorkerKeepsTheRecord(t *testing.T) {
	reg, chats := fleet(t)
	ctx := context.Background()
	term := &fakeTerminal{screen: emptyInput}
	withFakes(t, term)
	startWorker = func(context.Context, string, ...string) error { return errors.New("no process") }
	at, old := "fake:1", launch.Spec{Bin: "/old/claude"}.Encode()
	before, err := reg.Set(ctx, chats["alpha"].ChatID, registry.Patch{Terminal: &at, Launch: &old})
	if err != nil {
		t.Fatal(err)
	}
	_, err = run(t, reg, nil, "reload", `{"chat":"alpha","bin":"/new/claude","model":"m2"}`)
	expect(t, "reload", errText(err), "no process")
	c, err := reg.Get(ctx, before.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "the record", []any{c.Launch, c.Model, c.Directory}, []any{old, "m1", "/work/one"})
	_, waits, err := reg.PendingReload(ctx, before.ChatID)
	expect(t, "no restart left waiting", []any{waits, err}, []any{false, nil})
}

// A then message that cannot be queued is reported with the chat that took the reloaded one's place.
func TestReloadNewNamesTheSuccessorWhenAThenFails(t *testing.T) {
	reg, chats := fleet(t)
	ctx := context.Background()
	withFakes(t, nil)
	alpha := chats["alpha"]
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "claude", SessionID: "s-alpha", Source: "exit"}); err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]any{"chat": alpha.ChatID, "new": true, "then": []string{"ok", strings.Repeat("x", registry.MaxBody+1)}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(ctx, reg, nil, "reload", args)
	next := byName(t, reg, "alpha")
	for _, c := range []registry.Chat{next} {
		if c.ChatID == alpha.ChatID {
			t.Fatalf("alpha still names the old chat")
		}
	}
	expect(t, "reload", errText(err), fmt.Sprintf("reload: chat %s was reloaded as %s, but then message 2 of 2: message is %d bytes; the limit is %d", alpha.ChatID, next.ChatID, registry.MaxBody+1, registry.MaxBody))
}
