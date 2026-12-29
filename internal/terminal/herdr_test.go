package terminal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// fakeHerdr is a Herdr server on a private socket: workspaces, and panes whose
// commands are real processes. herdr_live_test.go runs the same acts on the real one.
type fakeHerdr struct {
	t      *testing.T
	socket string
	mu     sync.Mutex
	calls  []string // every method that changes something, with what it was given
	spaces []map[string]any
	panes  []*fakePane
	closed []*fakePane
	reads  []string // the source each pane.read asked for
	seq    int
	// answer replaces the server's own answer to a method: a raw line, "" to never answer.
	answer map[string]string
	// slow holds back the server's answer to a method.
	slow map[string]time.Duration
	bare bool // pane.move answers no terminal id
}

type fakePane struct {
	herdrPane
	label string
	cmd   *exec.Cmd
	pid   int
	done  chan struct{}
}

func startHerdr(t *testing.T) *fakeHerdr {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd") // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHerdr{t: t, socket: filepath.Join(dir, "herdr.sock"), answer: map[string]string{}, slow: map[string]time.Duration{}}
	l, err := net.Listen("unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		l.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range append(f.panes, f.closed...) {
			f.kill(p)
		}
		os.RemoveAll(dir)
	})
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, err := bufio.NewReader(conn).ReadBytes('\n')
				if err != nil {
					return
				}
				if out := f.serve(line); out != "" {
					fmt.Fprintln(conn, out)
				} else {
					<-stop
				}
			}()
		}
	}()
	t.Setenv("HERDR_SOCKET_PATH", f.socket)
	return f
}

func (f *fakeHerdr) kill(p *fakePane) {
	if p.cmd != nil {
		p.cmd.Process.Kill()
		<-p.done
	}
}

func (f *fakeHerdr) serve(line []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req struct {
		Method string
		Params map[string]any
	}
	if err := json.Unmarshal(line, &req); err != nil {
		f.t.Errorf("request %q: %v", line, err)
	}
	switch req.Method {
	case "ping", "pane.list", "pane.get", "pane.process_info", "workspace.list", "tab.get", "pane.read":
	default:
		params, _ := json.Marshal(req.Params)
		f.calls = append(f.calls, req.Method+" "+string(params))
	}
	time.Sleep(f.slow[req.Method])
	if out, ok := f.answer[req.Method]; ok {
		return out
	}
	result, code := f.act(req.Method, req.Params)
	out := map[string]any{"id": "crosschat", "result": result}
	if code != "" {
		out = map[string]any{"id": "crosschat", "error": map[string]any{"code": code, "message": "refused"}}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		f.t.Error(err)
	}
	return string(raw)
}

func (f *fakeHerdr) id(prefix string) string { f.seq++; return fmt.Sprintf("%s%d", prefix, f.seq) }

func (f *fakeHerdr) add(p *fakePane) *fakePane {
	p.PaneID, p.TerminalID = f.id("p"), f.id("term_")
	f.panes = append(f.panes, p)
	return p
}

func (f *fakeHerdr) act(method string, in map[string]any) (map[string]any, string) {
	str := func(k string) string { s, _ := in[k].(string); return s }
	at := slices.IndexFunc(f.panes, func(p *fakePane) bool { return p.PaneID == str("pane_id") })
	if strings.HasPrefix(method, "pane.") && method != "pane.list" && at < 0 {
		return nil, "pane_not_found"
	}
	ok := map[string]any{"type": "ok"}
	switch method {
	case "ping":
		return map[string]any{"version": "9.9.9", "protocol": 22}, ""
	case "pane.list":
		return map[string]any{"panes": f.panes}, ""
	case "pane.get":
		return map[string]any{"pane": f.panes[at]}, ""
	case "pane.process_info":
		return map[string]any{"process_info": map[string]any{"shell_pid": f.panes[at].pid}}, ""
	case "pane.read":
		f.reads = append(f.reads, str("source"))
		return map[string]any{"read": map[string]any{"text": "a\nb\nc\n \n"}}, ""
	case "pane.send_keys", "pane.send_text", "pane.send_input", "pane.focus":
		return ok, ""
	case "pane.close":
		if p := f.panes[at]; p.cmd != nil {
			p.cmd.Process.Signal(syscall.SIGHUP) // all the real one does: a process may live on
			f.closed = append(f.closed, p)
		}
		f.panes = slices.Delete(f.panes, at, at+1)
		return ok, ""
	case "pane.move":
		p, to := f.panes[at], in["destination"].(map[string]any)
		if to["type"] == "tab" {
			p.TabID = to["tab_id"].(string)
		} else {
			p.WorkspaceID, p.TabID, p.label = to["workspace_id"].(string), f.id("t"), to["label"].(string)
		}
		p.PaneID = f.id("p") // the real one changes it too
		if f.bare {
			return map[string]any{"move_result": map[string]any{"pane": herdrPane{PaneID: p.PaneID}}}, ""
		}
		return map[string]any{"move_result": map[string]any{"pane": p}}, ""
	case "workspace.list":
		return map[string]any{"workspaces": f.spaces}, ""
	case "workspace.create":
		w := map[string]any{"workspace_id": f.id("w"), "label": str("label")}
		f.spaces = append(f.spaces, w)
		p := f.add(&fakePane{herdrPane: herdrPane{WorkspaceID: w["workspace_id"].(string), TabID: f.id("t")}, pid: 999999})
		return map[string]any{"workspace": w, "tab": map[string]any{"tab_id": p.TabID}}, ""
	case "workspace.close":
		f.spaces = slices.DeleteFunc(f.spaces, func(w map[string]any) bool { return w["workspace_id"] == str("workspace_id") })
		return ok, ""
	case "tab.get":
		for _, p := range f.panes {
			if p.TabID == str("tab_id") {
				return map[string]any{"tab": map[string]any{"label": p.label}}, ""
			}
		}
		return nil, "tab_not_found"
	case "tab.rename":
		for _, p := range f.panes {
			if p.TabID == str("tab_id") {
				p.label = str("label")
			}
		}
		return ok, ""
	case "tab.close":
		f.panes = slices.DeleteFunc(f.panes, func(p *fakePane) bool { return p.TabID == str("tab_id") })
		return ok, ""
	case "layout.apply":
		root := in["root"].(map[string]any)
		p := &fakePane{label: str("tab_label"), done: make(chan struct{})}
		p.WorkspaceID, p.TabID, p.Cwd = str("workspace_id"), f.id("t"), root["cwd"].(string)
		if tab := str("tab_id"); tab != "" {
			i := slices.IndexFunc(f.panes, func(p *fakePane) bool { return p.TabID == tab })
			p.WorkspaceID, p.TabID = f.panes[i].WorkspaceID, tab
			f.panes = slices.Delete(f.panes, i, i+1)
		}
		var argv []string
		for _, a := range root["command"].([]any) {
			argv = append(argv, a.(string))
		}
		p.cmd = exec.Command(argv[0], argv[1:]...)
		p.cmd.Dir, p.cmd.Env = p.Cwd, os.Environ()
		env, _ := root["env"].(map[string]any)
		for k, v := range env {
			p.cmd.Env = append(p.cmd.Env, k+"="+v.(string))
		}
		if err := p.cmd.Start(); err != nil {
			return nil, "layout_apply_failed"
		}
		p.pid = p.cmd.Process.Pid
		go func() { p.cmd.Wait(); close(p.done) }()
		f.add(p)
		return map[string]any{"layout": map[string]any{"root": map[string]any{"pane_id": p.PaneID}}}, ""
	}
	return nil, "invalid_request"
}

func (f *fakeHerdr) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

// methods is took without what each call was given.
func (f *fakeHerdr) methods() string {
	var names []string
	for _, c := range f.took() {
		name, _, _ := strings.Cut(c, " ")
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

func (f *fakeHerdr) set(method, answer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer[method] = answer
}

func (f *fakeHerdr) clear(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.answer, method)
}

// find is the pane of ref's terminal as the server has it now, nil when it has none.
func (f *fakeHerdr) find(ref Ref) *fakePane {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, terminal, _ := splitHerdrRef(ref)
	for _, p := range f.panes {
		if p.TerminalID == terminal {
			copied := *p
			return &copied
		}
	}
	return nil
}

func (f *fakeHerdr) spawn(space string, argv ...string) Ref {
	f.t.Helper()
	b, err := Pick("herdr")
	if err != nil {
		f.t.Fatal(err)
	}
	ref, err := b.Spawn(context.Background(), Command{Argv: argv, Dir: "/tmp"}, "chat", space)
	if err != nil {
		f.t.Fatal(err)
	}
	f.took()
	return ref
}

func (f *fakeHerdr) owner(ref Ref) proc.Process {
	f.t.Helper()
	pid := f.find(ref).pid
	start, err := proc.Start(pid)
	if err != nil {
		f.t.Fatal(err)
	}
	return proc.Process{PID: pid, Start: start}
}

func (f *fakeHerdr) backend(ref Ref, owner proc.Process) Backend {
	f.t.Helper()
	b, err := For(ref, owner)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// quick shortens every bound, so a server that never answers is given up on at once.
func quick(t *testing.T) {
	ask, act, birth, read, grace := herdrAsk, herdrAct, herdrMake, herdrRead, respawnGrace
	herdrAsk, herdrAct, herdrMake, herdrRead, respawnGrace = 150*time.Millisecond, 150*time.Millisecond, 150*time.Millisecond, 150*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { herdrAsk, herdrAct, herdrMake, herdrRead, respawnGrace = ask, act, birth, read, grace })
}

func expect(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Errorf("%s = %q; want %q", what, got, want)
	}
}

func TestHerdrSpawnsShowsDrivesPlacesAndCloses(t *testing.T) {
	f := startHerdr(t)
	ctx := context.Background()
	// Resolved, as a shell's PWD names it.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "shop")
	sub := filepath.Join(project, "src")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := Pick("herdr")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(project, "out")
	ref, err := b.Spawn(ctx, Command{Argv: []string{"sh", "-c", `echo "$A|$B|$PWD" > ` + out + `; exec sleep 600`}, Env: map[string]string{"A": "two words", "B": ""}, Dir: sub}, "first", "")
	if err != nil {
		t.Fatal(err)
	}
	p := f.find(ref)
	expect(t, "Ref", ref, "herdr:"+f.socket+":"+p.TerminalID)
	expect(t, "tab", p.label, "first")
	// The default space is the project; its workspace's starting tab becomes the chat's.
	expect(t, "workspaces", f.spaces, []map[string]any{{"workspace_id": "w1", "label": "shop"}})
	expect(t, "panes", len(f.panes), 1)
	expect(t, "command output", waitFile(t, out), "two words||"+sub+"\n")
	second, err := b.Spawn(ctx, Command{Argv: []string{"sleep", "600"}, Dir: project}, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "workspaces after a second chat", len(f.spaces), 1)
	f.took()

	b = f.backend(ref, f.owner(ref))
	pane := fmt.Sprintf("%q", p.PaneID)
	for _, row := range []struct {
		name string
		act  func() error
		want []string
	}{
		{"keys", func() error { return b.Keys(ctx, ref, []string{"Enter", "PageUp"}, false, time.Millisecond) }, []string{`pane.send_keys {"keys":["Enter"],"pane_id":` + pane + `}`, `pane.send_text {"pane_id":` + pane + `,"text":"\u001b[5~"}`}},
		{"literal keys", func() error { return b.Keys(ctx, ref, []string{"Enter"}, true, 0) }, []string{`pane.send_text {"pane_id":` + pane + `,"text":"Enter"}`}},
		{"prompt", func() error { return b.Prompt(ctx, ref, "one\r\n\ttwo\x1b[201~\x03 é") }, []string{`pane.send_input {"keys":["Enter"],"pane_id":` + pane + `,"text":"one\n\ttwo[201~ é"}`}},
		{"show from the same Herdr", func() error {
			attach, err := b.Show(ctx, ref, second)
			expect(t, "attach", attach, []string(nil))
			return err
		}, []string{`pane.focus {"pane_id":` + pane + `}`}},
		{"show from elsewhere", func() error {
			attach, err := b.Show(ctx, ref, "tmux:/tmp/x:%1")
			expect(t, "attach", strings.Join(attach, " "), "env -u HERDR_ENV -u HERDR_PANE_ID -u HERDR_TAB_ID -u HERDR_WORKSPACE_ID HERDR_SOCKET_PATH="+f.socket+" herdr terminal attach "+p.TerminalID)
			return err
		}, nil},
		{"place where it is", func() error { return b.Place(ctx, ref, "shop") }, nil},
		{"capture", func() error {
			all, err := b.Capture(ctx, ref, 0)
			expect(t, "capture", all, "a\nb\nc")
			last, lerr := b.Capture(ctx, ref, 2)
			expect(t, "capture of 2 lines", last, "b\nc")
			return errors.Join(err, lerr)
		}, nil},
	} {
		if err := row.act(); err != nil {
			t.Errorf("%s: %v", row.name, err)
		}
		expect(t, row.name, f.took(), row.want)
	}
	f.reads = nil
	visible, err := b.Capture(ctx, ref, Visible)
	expect(t, "visible capture", []any{visible, err, f.reads}, []any{"a\nb\nc", nil, []string{"visible"}})
	if _, err := b.Capture(ctx, ref, -1); err == nil {
		t.Error("Capture with tail -1 succeeded")
	}
	if err := b.Prompt(ctx, ref, " \x1b\n"); err == nil || err.Error() != "terminal: empty prompt" {
		t.Errorf("Prompt of nothing = %v; want the empty-prompt error", err)
	}

	// Rename titles the tab the pane has to itself, never one it shares.
	if err := b.Rename(ctx, ref, "renamed"); err != nil {
		t.Fatal(err)
	}
	expect(t, "rename", f.took(), []string{`tab.rename {"label":"renamed","tab_id":"` + f.find(ref).TabID + `"}`})
	move := func(tab string) (was string) {
		id := f.find(second).TerminalID
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.panes {
			if p.TerminalID == id {
				was, p.TabID = p.TabID, tab
			}
		}
		return was
	}
	own := move(f.find(ref).TabID)
	if err := b.Rename(ctx, ref, "shared"); !errors.Is(err, ErrSharedWindow) {
		t.Errorf("Rename in a shared tab = %v; want ErrSharedWindow", err)
	}
	expect(t, "rename of a shared tab", f.took(), []string(nil))
	move(own)
	if err := b.Rename(ctx, ref, "first"); err != nil {
		t.Fatal(err)
	}
	f.took()

	// The ref stays valid while the pane moves, its pane id changing each time.
	if err := b.Place(ctx, ref, "other"); err != nil {
		t.Fatal(err)
	}
	moved := f.find(ref)
	expect(t, "tab after Place", moved.label, "first")
	expect(t, "Place left only the chats' panes", len(f.panes), 2)
	if moved.PaneID == p.PaneID || moved.WorkspaceID == p.WorkspaceID {
		t.Errorf("pane after Place = %+v; want it in another workspace than %+v", moved.herdrPane, p.herdrPane)
	}
	if err := b.Place(ctx, ref, ""); err != nil {
		t.Fatal(err)
	}
	expect(t, "workspace after Place into the default space", f.find(ref).WorkspaceID, p.WorkspaceID)
	if alive, err := b.Alive(ctx, ref); !alive || err != nil {
		t.Errorf("Alive after two moves = %v, %v; want true", alive, err)
	}
	if err := b.Close(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if alive, err := f.backend(ref, proc.Process{}).Alive(ctx, ref); alive || err != nil {
		t.Errorf("Alive after Close = %v, %v; want false", alive, err)
	}

	for _, row := range []struct {
		name string
		cmd  Command
		want string
	}{
		{"empty command", Command{Dir: "/tmp"}, "terminal: empty command"},
		{"missing folder", Command{Argv: []string{"cat"}, Dir: "/no/such/folder"}, "terminal: the folder: stat /no/such/folder: no such file or directory"},
		{"a file as folder", Command{Argv: []string{"cat"}, Dir: out}, "terminal: " + out + " is not a folder"},
		{"missing command", Command{Argv: []string{"/no/such/command"}, Dir: "/tmp"}, "terminal: the command: stat /no/such/command: no such file or directory"},
	} {
		before := len(f.spaces)
		if ref, err := b.Spawn(ctx, row.cmd, "x", "fresh"); ref != "" || err == nil || err.Error() != row.want {
			t.Errorf("Spawn with %s = %q, %v; want %s", row.name, ref, err, row.want)
		}
		expect(t, "workspaces after "+row.name, len(f.spaces), before)
	}
}

// A loaded Herdr makes a tab seconds after it was asked; a start given up on
// leaves no chat, though Herdr still makes the tab when it gets to it.
func TestHerdrStartWaitsForASlowServerAndUndoesOneThatNeverAnswers(t *testing.T) {
	f := startHerdr(t)
	quick(t)
	herdrAsk, herdrMake = 5*time.Second, 5*time.Second
	f.slow["workspace.create"], f.slow["layout.apply"] = 2*herdrAct, 2*herdrAct
	ref := f.spawn("s", "sleep", "600")
	if f.find(ref) == nil || len(f.panes) != 1 {
		t.Errorf("a slow start = %s with %d panes; want the one chat", ref, len(f.panes))
	}

	b, err := Pick("herdr")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	herdrMake = 150 * time.Millisecond
	f.set("layout.apply", "")
	ran := filepath.Join(dir, "ran")
	if ref, err := b.Spawn(context.Background(), Command{Argv: []string{"sh", "-c", "echo ran > " + ran}, Dir: dir}, "x", "s"); ref != "" || !silent(err) {
		t.Fatalf("Spawn never answered = %q, %v; want the silence", ref, err)
	}
	var asked map[string]any
	calls := f.took()
	if err := json.Unmarshal([]byte(strings.TrimPrefix(calls[len(calls)-1], "layout.apply ")), &asked); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, code := f.act("layout.apply", asked); code != "" {
		t.Fatalf("the late tab: %s", code)
	}
	<-f.panes[len(f.panes)-1].done
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a tab made after its start failed ran the chat (%v)", err)
	}
}

func waitFile(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if raw, err := os.ReadFile(path); err == nil && strings.HasSuffix(string(raw), "\n") {
			return string(raw)
		}
	}
	t.Fatalf("%s was never written", path)
	return ""
}

func TestHerdrRespawnKeepsThePlaceAndNeverRunsBoth(t *testing.T) {
	f := startHerdr(t)
	ctx := context.Background()
	quick(t)
	herdrAct, herdrMake = 5*time.Second, 5*time.Second
	ref := f.spawn("s", "sh", "-c", "trap '' HUP TERM; exec sleep 60")
	was, owner := f.find(ref), f.owner(ref)
	b := f.backend(ref, owner)
	out := filepath.Join(t.TempDir(), "out")
	cmd := Command{Argv: []string{"sh", "-c", fmt.Sprintf(`kill -0 %d 2>/dev/null && echo both > %s || echo "alone $0 $A" > %s; exec sleep 60`, owner.PID, out, out), "q'\"$x"}, Env: map[string]string{"A": "1"}}
	next, err := b.Respawn(ctx, ref, cmd)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "the new process", waitFile(t, out), "alone q'\"$x 1\n")
	now := f.find(next)
	expect(t, "tab and folder", []string{now.TabID, now.Cwd}, []string{was.TabID, "/tmp"})
	expect(t, "calls", f.methods(), "layout.apply pane.move pane.close")
	if next == ref || f.find(ref) != nil || len(f.panes) != 1 {
		t.Errorf("Respawn of %s = %s with %d panes; want one new terminal in its place", ref, next, len(f.panes))
	}

	f.bare = true
	if next, err = f.backend(next, f.owner(next)).Respawn(ctx, next, Command{Argv: []string{"sleep", "60"}}); err != nil || f.find(next) == nil {
		t.Fatalf("Respawn when the move names no terminal = %q, %v; want a ref that finds its pane", next, err)
	}
	f.bare = false
	f.took()

	// A command naming a folder starts there, as a reload into another directory does.
	cmd.Dir = t.TempDir()
	if next, err = f.backend(next, f.owner(next)).Respawn(ctx, next, cmd); err != nil {
		t.Fatal(err)
	}
	expect(t, "the named folder", f.find(next).Cwd, cmd.Dir)
	f.took()

	// Whatever goes wrong before the old pane closes leaves the chat as it was.
	owner = f.owner(next)
	b = f.backend(next, owner)
	for _, row := range []struct{ name, method, answer string }{
		{"the new tab is refused", "layout.apply", `{"error":{"code":"layout_apply_failed","message":"no"}}`},
		{"the new tab is never confirmed", "layout.apply", ""},
		{"the move is refused", "pane.move", `{"error":{"code":"tab_not_found","message":"no"}}`},
		{"the close is refused", "pane.close", `{"error":{"code":"internal","message":"no"}}`},
		{"the close is never confirmed", "pane.close", ""},
	} {
		f.set(row.method, row.answer)
		herdrAct, herdrMake = 150*time.Millisecond, 150*time.Millisecond
		if got, err := b.Respawn(ctx, next, cmd); got != "" || err == nil {
			t.Errorf("Respawn when %s = %q, %v; want an error", row.name, got, err)
		}
		f.clear(row.method)
		if !proc.Alive(owner.PID, owner.Start) || f.find(next) == nil {
			t.Fatalf("the chat's process is gone after a Respawn when %s", row.name)
		}
	}
	herdrAct, herdrMake = 5*time.Second, 5*time.Second
	if got, err := b.Respawn(ctx, next, Command{}); got != "" || err == nil {
		t.Errorf("Respawn with an empty command = %q, %v; want an error", got, err)
	}
}

// A ref is proven before every act: the pane must hold the chat's own process.
func TestHerdrActsOnlyOnThePaneItsOwnerRunsIn(t *testing.T) {
	f := startHerdr(t)
	ctx := context.Background()
	ref, other := f.spawn("s", "sh", "-c", "sleep 60 & wait"), f.spawn("s", "sleep", "600")
	owner, stranger := f.owner(ref), proc.Process{PID: os.Getpid()}
	refusesEveryAct(t, ref, []proc.Process{stranger, {PID: owner.PID, Start: "an earlier process"}})
	expect(t, "acts done for strangers", f.took(), []string(nil))

	// A chat deeper in the pane than its first process is the pane's too.
	var raw []byte
	var err error
	for deadline := time.Now().Add(10 * time.Second); ; { // the shell may not have forked its sleep yet
		if raw, err = exec.Command("pgrep", "-P", fmt.Sprint(owner.PID)).Output(); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no child of the pane's process %d: %v", owner.PID, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var child int
	fmt.Sscan(string(raw), &child)
	if err := f.backend(ref, proc.Process{PID: child}).Keys(ctx, ref, []string{"x"}, true, 0); err != nil {
		t.Errorf("Keys for a child of the pane's process: %v", err)
	}
	f.took()

	// A handoff renames every terminal: the chat's process leads to its pane.
	f.mu.Lock()
	for _, p := range f.panes {
		p.TerminalID = f.id("term_")
	}
	target := f.panes[0].PaneID
	f.mu.Unlock()
	if err := f.backend(ref, owner).Keys(ctx, ref, []string{"x"}, true, 0); err != nil {
		t.Errorf("Keys after a handoff: %v", err)
	}
	expect(t, "keys after a handoff", f.took(), []string{`pane.send_text {"pane_id":"` + target + `","text":"x"}`})
	// With no process to prove it by, a renamed terminal is gone, whatever shows in its place now.
	if err := f.backend(other, proc.Process{}).Keys(ctx, other, []string{"x"}, true, 0); !errors.Is(err, ErrNoTerminal) {
		t.Errorf("Keys on a terminal that is gone = %v; want ErrNoTerminal", err)
	}
	// One pane that names no process does not hide the chat's own, further on.
	f.mu.Lock()
	f.panes = slices.Insert(f.panes, 0, &fakePane{herdrPane: herdrPane{PaneID: "p-blind", TerminalID: "term_blind"}})
	f.mu.Unlock()
	if err := f.backend(ref, owner).Keys(ctx, ref, []string{"x"}, true, 0); err != nil {
		t.Errorf("Keys past a pane with no process: %v", err)
	}
	f.mu.Lock()
	f.panes = f.panes[1:]
	f.mu.Unlock()
	f.took()

	// A pane whose process Herdr does not name proves nothing.
	f.set("pane.process_info", `{"result":{"process_info":{}}}`)
	if alive, err := f.backend(ref, owner).Alive(ctx, ref); alive || err == nil || errors.Is(err, ErrNoTerminal) {
		t.Errorf("Alive with no process named = %v, %v; want an error that says so", alive, err)
	}
	expect(t, "acts done on what was not proven", f.took(), []string(nil))
}

func TestHerdrPromptIsSentOnce(t *testing.T) {
	f := startHerdr(t)
	quick(t)
	ref := f.spawn("s", "sleep", "600")
	b := f.backend(ref, f.owner(ref))
	for _, row := range []struct {
		name, method, answer string
		unconfirmed          bool
		sent                 string
	}{
		{"never answered", "pane.send_input", "", true, "pane.send_input"},
		{"answered with nonsense", "pane.send_input", "{", true, "pane.send_input"},
		{"answered with neither result nor error", "pane.send_input", `{"id":"crosschat"}`, true, "pane.send_input"},
		{"refused", "pane.send_input", `{"error":{"code":"pane_not_found","message":"gone"}}`, false, "pane.send_input"},
		{"not reached: the list was never answered", "pane.list", "", false, ""},
	} {
		f.set(row.method, row.answer)
		begin := time.Now()
		err := b.Prompt(context.Background(), ref, "hello")
		if err == nil || errors.Is(err, ErrUnconfirmed) != row.unconfirmed {
			t.Errorf("Prompt %s = %v; want ErrUnconfirmed %v", row.name, err, row.unconfirmed)
		}
		if took := time.Since(begin); took > 3*time.Second {
			t.Errorf("Prompt %s took %s", row.name, took)
		}
		f.clear(row.method)
		expect(t, "sent when "+row.name, f.methods(), row.sent)
	}
	if err := b.Prompt(context.Background(), ref, strings.Repeat("x", herdrRequestMax)); err == nil || errors.Is(err, ErrUnconfirmed) {
		t.Errorf("Prompt over Herdr's limit = %v; want a plain error", err)
	}
	expect(t, "sent over the limit", f.methods(), "")
}

func TestHerdrThatCannotBeUsedIsNamedInTime(t *testing.T) {
	quick(t)
	bin := t.TempDir()
	if err := testjail.WriteExecutable(filepath.Join(bin, "herdr"), []byte("#!/bin/sh\nexit 97\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testjail.WriteExecutable(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nexit 97\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name, ping string
		down       bool   // nothing listens
		path       string // PATH
		inside     string // HERDR_ENV
		want       string // Pick("herdr")'s error, {s} the socket
		auto       string // Pick("auto"): the backend, "none", or "error" for the same error
	}{
		{"running", `{"result":{"version":"9","protocol":22}}`, false, bin, "", "", "herdr"},
		{"newer", `{"result":{"version":"10","protocol":23}}`, false, bin, "", "", "herdr"},
		{"too old", `{"result":{"version":"0.8.0","protocol":21}}`, false, bin, "", "terminal herdr: herdr at {s} is too old: version 0.8.0 speaks protocol 21, crosschat needs 22; update Herdr and restart its server", "error"},
		{"not answering", "", false, bin, "", "terminal herdr: herdr ping at {s}: no answer, it may still be carried out: no answer within 150ms", "error"},
		{"refusing", `{"error":{"code":"busy","message":"not now"}}`, false, bin, "", "terminal herdr: herdr ping at {s}: not now (busy)", "error"},
		{"not running", "", true, bin, "", "terminal herdr: herdr ping at {s}: herdr is not running", "tmux"},
		{"not running, around this process", "", true, bin, "1", "terminal herdr: herdr ping at {s}: herdr is not running", "error"},
		{"not installed", "", true, "/no/such/dir", "", "terminal herdr: herdr ping at {s}: herdr is not running, and no herdr command is on PATH", "none"},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := startHerdr(t)
			f.set("ping", row.ping)
			socket := f.socket
			if row.down {
				socket += ".none"
			}
			t.Setenv("HERDR_SOCKET_PATH", socket)
			t.Setenv("PATH", row.path)
			t.Setenv("HERDR_ENV", row.inside)
			want := strings.ReplaceAll(row.want, "{s}", socket)
			for name, wanted := range map[string]string{"herdr": "herdr", "auto": row.auto} {
				begin := time.Now()
				b, err := Pick(name)
				got := "none"
				if b != nil {
					got = b.Name()
				}
				if name == "herdr" && want != "" || wanted == "error" {
					if b != nil || err == nil || err.Error() != want {
						t.Errorf("Pick(%s) = %s, %v; want the error %s", name, got, err, want)
					}
				} else if err != nil || got != wanted {
					t.Errorf("Pick(%s) = %s, %v; want %s", name, got, err, wanted)
				}
				if took := time.Since(begin); took > 2*time.Second {
					t.Errorf("Pick(%s) took %s", name, took)
				}
			}
			if want == "" {
				return
			}
			// A stored pane says the same, and only a server that is gone means a dead pane.
			ref := Ref("herdr:" + socket + ":term_1")
			b := f.backend(ref, proc.Process{})
			if _, err := b.Capture(context.Background(), ref, 0); err == nil || "terminal herdr: "+err.Error() != want {
				t.Errorf("Capture = %v; want %s", err, want)
			}
			if alive, err := b.Alive(context.Background(), ref); alive || (err == nil) != row.down {
				t.Errorf("Alive = %v, %v; want an error only when Herdr runs", alive, err)
			}
		})
	}
}

func TestHereFindsTheHerdrPaneThisProcessRunsIn(t *testing.T) {
	f := startHerdr(t)
	quick(t)
	ctx := context.Background()
	other, mine := f.spawn("s", "sleep", "600"), f.spawn("s", "sleep", "600")
	f.mu.Lock()
	for _, p := range f.panes {
		if strings.HasSuffix(string(mine), ":"+p.TerminalID) {
			p.pid = os.Getppid() // this process's own ancestor
		}
	}
	f.mu.Unlock()
	tmux := map[string]string{"TMUX": "/tmp/no-such-tmux,1,0", "TMUX_PANE": "%7"}
	server(t)
	real := spawn(t, []string{"cat"}, "")
	socket, pane, _ := splitRef(real)
	me := fmt.Sprintf("find the pane of process %d: ", os.Getpid())
	for _, row := range []struct {
		name   string
		pane   string
		socket string
		tmux   map[string]string
		answer string // of pane.list; "-" the server's own
		want   Ref
		err    string
	}{
		{"named by HERDR_PANE_ID", f.find(mine).PaneID, f.socket, nil, "-", mine, ""},
		{"HERDR_PANE_ID of another pane", f.find(other).PaneID, f.socket, nil, "-", mine, ""},
		{"HERDR_PANE_ID of a pane that is gone", "p99", f.socket, nil, "-", mine, ""},
		{"Herdr inside tmux", f.find(mine).PaneID, f.socket, tmux, "-", mine, ""},
		{"no Herdr runs: the variables were inherited", "p1", f.socket + ".none", nil, "-", "", ""},
		{"no Herdr runs, in tmux", "p1", f.socket + ".none", tmux, "-", "tmux:/tmp/no-such-tmux:%7", ""},
		{"Herdr never answers", "p99", f.socket, nil, "", "", me + "herdr pane.list at " + f.socket + ": no answer, it may still be carried out: no answer within 150ms"},
		{"Herdr never answers and tmux does not prove it", "p99", f.socket, map[string]string{"TMUX": socket + ",1,0", "TMUX_PANE": pane}, "", "", me + "herdr pane.list at " + f.socket + ": no answer, it may still be carried out: no answer within 150ms"},
	} {
		if row.answer != "-" {
			f.set("pane.list", row.answer)
		}
		env := map[string]string{"HERDR_ENV": "1", "HERDR_SOCKET_PATH": row.socket, "HERDR_PANE_ID": row.pane}
		for k, v := range row.tmux {
			env[k] = v
		}
		got, err := Here(ctx, func(k string) string { return env[k] })
		if got != row.want || (err == nil) != (row.err == "") || (err != nil && err.Error() != row.err) {
			t.Errorf("Here, %s = %q, %v; want %q, %q", row.name, got, err, row.want, row.err)
		}
		f.clear("pane.list")
	}
	// Another process is found by its own lineage, not this one's; one that ended is in none.
	theirs := f.owner(other)
	f.mu.Lock()
	for _, p := range f.panes {
		p.pid = p.cmd.Process.Pid // the fake's panes are children of this process, and so of its ancestors
	}
	f.mu.Unlock()
	envOf := func(ref Ref) func(string) string {
		env := map[string]string{"HERDR_ENV": "1", "HERDR_SOCKET_PATH": f.socket, "HERDR_PANE_ID": f.find(ref).PaneID}
		return func(k string) string { return env[k] }
	}
	if got, err := Of(ctx, theirs, envOf(mine)); got != other || err != nil {
		t.Errorf("Of the process of %s = %q, %v", other, got, err)
	}
	if got, err := Of(ctx, proc.Process{PID: theirs.PID, Start: "an earlier process"}, envOf(other)); got != "" || !errors.Is(err, ErrNoTerminal) {
		t.Errorf("Of a process that ended = %q, %v; want ErrNoTerminal", got, err)
	}
	// In no pane at all.
	env := map[string]string{"HERDR_ENV": "1", "HERDR_SOCKET_PATH": f.socket}
	if err := f.backend(mine, proc.Process{}).Close(ctx, mine); err != nil {
		t.Fatal(err)
	}
	if got, err := Here(ctx, func(k string) string { return env[k] }); got != "" || err != nil {
		t.Errorf("Here in no pane = %q, %v; want none", got, err)
	}
}

func TestHerdrSocketIsTheOneHerdrItselfUses(t *testing.T) {
	for _, row := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"HERDR_SOCKET_PATH": "/s", "HERDR_SESSION": "x", "HOME": "/h"}, "/s"},
		{map[string]string{"HOME": "/h"}, "/h/.config/herdr/herdr.sock"},
		{map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/c"}, "/c/herdr/herdr.sock"},
		{map[string]string{"HOME": "/h", "HERDR_SESSION": "work"}, "/h/.config/herdr/sessions/work/herdr.sock"},
		{map[string]string{"HOME": "/h", "HERDR_SESSION": "default"}, "/h/.config/herdr/herdr.sock"},
		{map[string]string{"HOME": "/h", "HERDR_SESSION": "../x"}, ""},
		{map[string]string{}, ""},
	} {
		got, err := herdrSocket(func(k string) string { return row.env[k] })
		if got != row.want || (err == nil) != (row.want != "") {
			t.Errorf("herdrSocket(%v) = %q, %v; want %q", row.env, got, err, row.want)
		}
	}
}

func TestHerdrKeysFollowTmuxNames(t *testing.T) {
	for _, row := range []struct{ key, name, text string }{
		{"Enter", "Enter", ""}, {"escape", "Escape", ""}, {"BSpace", "backspace", ""}, {"BTab", "shift+Tab", ""}, {"F12", "F12", ""},
		{"C-c", "ctrl+c", ""}, {"M-Enter", "alt+Enter", ""}, {"C-M-S-Up", "ctrl+alt+shift+Up", ""}, {"C-Space", "ctrl+Space", ""}, {"C--", "ctrl+-", ""},
		{"Home", "", "\x1b[H"}, {"C-End", "", "\x1b[1;5F"}, {"DC", "", "\x1b[3~"}, {"S-PPage", "", "\x1b[5;2~"}, {"M-NPage", "", "\x1b[6;3~"},
		{"a", "", "a"}, {"^", "", "^"}, {"hello", "", "hello"}, {"C-hello", "", "C-hello"}, {"X-a", "", "X-a"}, {"C-", "", "C-"}, {"", "", ""},
	} {
		if name, text := herdrKey(row.key); name != row.name || text != row.text {
			t.Errorf("herdrKey(%q) = %q, %q; want %q, %q", row.key, name, text, row.name, row.text)
		}
	}
}
