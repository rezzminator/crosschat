package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

const (
	threadOne = "01a29999-e416-70e2-ac69-01475838b635"
	threadTwo = "01a29999-0000-70e2-ac69-000000000002"
)

// appServer plays a Codex app server on a unix socket: it answers a request
// "METHOD THREAD" (or "METHOD") with the JSON answers holds, an error answer
// for one it does not, and hangs up on one answered "gone".
type appServer struct {
	answers map[string]string
	mu      sync.Mutex
	asked   []string // each request but the handshake and the thread lookups
}

func (a *appServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	for {
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var m struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(raw, &m) != nil || m.ID == 0 {
			continue
		}
		var p map[string]any
		_ = json.Unmarshal(m.Params, &p)
		if _, ok := p["clientUserMessageId"]; ok {
			p["clientUserMessageId"] = "{id}"
		}
		if m.Method != "initialize" && m.Method != "thread/read" && m.Method != "thread/loaded/list" {
			said, _ := json.Marshal(p)
			a.mu.Lock()
			a.asked = append(a.asked, m.Method+" "+string(said))
			a.mu.Unlock()
		}
		answer, ok := a.answers[strings.TrimSpace(fmt.Sprint(m.Method, " ", p["threadId"]))]
		if !ok {
			answer, ok = a.answers[m.Method]
		}
		switch {
		case m.Method == "initialize":
			answer = `{}`
		case answer == "gone":
			return
		case !ok:
			_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"error":{"code":-32600,"message":"thread not found"}}`, m.ID))
			continue
		}
		// what a server says unasked comes between
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"method":"thread/status/changed","params":{}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"method":"item/tool/requestUserInput","params":{}}`, m.ID)) // its own ids run beside the client's
		_ = conn.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, `{"id":%d,"result":%s}`, m.ID, answer))
	}
}

// requests is asked as it stands; the server may still serve a connection.
func (a *appServer) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

func (a *appServer) listen(socket string) (*http.Server, error) {
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: a}
	go func() { _ = srv.Serve(ln) }()
	return srv, nil
}

// shortDir is a folder whose sockets fit a socket's path.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ccx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startAppServer(t *testing.T, socket string, answers map[string]string) *appServer {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &appServer{answers: answers}
	srv, err := a.listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return a
}

func read(thread, parent, cwd, path string, created int64) string {
	return fmt.Sprintf(`{"thread":{"id":%q,"parentThreadId":%q,"cwd":%q,"path":%q,"createdAt":%d}}`, thread, parent, cwd, path, created)
}

// Every state of a chat takes the one request, and a server's no leaves the
// message to `codex queue`; one that went unanswered is never sent again.
func TestCodexWakeGoesThroughTheAppServerThatRunsTheThread(t *testing.T) {
	const turn = `{"turn":{"id":"u1"}}`
	started := func(thread string) []string {
		return []string{`turn/start {"clientUserMessageId":"{id}","input":[{"text":"-hello\nthere","type":"text"}],"threadId":"` + thread + `"}`}
	}
	pending := registry.PendingSession("c1")
	aborted := `{"payload":{"type":"turn_aborted"}}` + "\n"
	for _, row := range []struct {
		name    string
		args    []string // the host's; {own} is the socket of the chat's own server
		change  func(*registry.Chat)
		answers map[string]string
		asked   []string
		queued  bool
		err     string // of the outcome: "" delivered
	}{
		{"idle on the home's server", nil, nil, map[string]string{"turn/start": turn}, started(threadOne), false, ""},
		{"busy", nil, func(c *registry.Chat) { c.State = registry.StateBusy }, map[string]string{"turn/start": turn}, started(threadOne), false, ""},
		{"interrupted", nil, func(c *registry.Chat) { writeRollout(t, c, aborted) }, map[string]string{"turn/start": turn}, started(threadOne), false, ""},
		{"a known thread before its first prompt", nil, func(c *registry.Chat) { c.PromptCount = 0; c.Home = c.Home + "/." }, map[string]string{"turn/start": turn}, started(threadOne), false, ""},
		{"on its own server", []string{"codex", "app-server", "--listen", "{own}"}, nil, map[string]string{"turn/start": turn}, started(threadOne), false, ""},
		{"fresh on its own server, a sub-agent beside it", []string{"codex", "app-server", "--listen", "{own}"}, func(c *registry.Chat) { c.SessionID, c.PromptCount = pending, 0 }, map[string]string{
			"thread/loaded/list": `{"data":["` + threadTwo + `","` + threadOne + `"]}`, "thread/read " + threadOne: read(threadOne, "", "/w", "", 0), "thread/read " + threadTwo: read(threadTwo, threadOne, "/w", "", 0),
			"turn/start": turn}, started(threadOne), false, ""},
		{"two threads on its own server", []string{"codex", "app-server", "--listen", "{own}"}, func(c *registry.Chat) { c.SessionID, c.PromptCount = pending, 0 }, map[string]string{
			"thread/loaded/list": `{"data":["` + threadTwo + `","` + threadOne + `"]}`, "thread/read": read(threadOne, "", "/w", "", 0), "turn/start": turn}, nil, false, FirstPromptWaits},
		{"a server that does not run the thread", nil, nil, nil, started(threadOne), true, ""},
		{"no daemon", []string{"codex", "--no-daemon"}, nil, map[string]string{"turn/start": turn}, nil, true, ""},
		{"no answer", nil, nil, map[string]string{"turn/start": "gone"}, started(threadOne), false, terminal.ErrUnconfirmed.Error()},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir, home := t.TempDir(), shortDir(t)
			fake := fakeCodex(t, dir)
			executableOf = func(int) (string, error) { return fake, nil }
			own := filepath.Join(home, "crosschat-9.sock")
			argsOf = func(pid int, start string) []string {
				if pid != 500 || start != "s" {
					return nil
				}
				out := slices.Clone(row.args)
				for i := range out {
					out[i] = strings.Replace(out[i], "{own}", "unix://"+own, 1)
				}
				return out
			}
			t.Cleanup(func() { executableOf, argsOf = proc.Executable, proc.Args })
			c := registry.Chat{ChatID: "c1", SessionID: threadOne, Home: home, HostPID: 500, HostStart: "s", State: registry.StateIdle, PromptCount: 1}
			rolloutIn(t, home, threadOne)
			if row.change != nil {
				row.change(&c)
			}
			socket := codexSharedSocket(home)
			if slices.Contains(row.args, "app-server") {
				socket = own
			}
			server := startAppServer(t, socket, row.answers)
			err := Codex{}.Wake(context.Background(), c, "-hello\nthere")
			if (err == nil) != (row.err == "") || err != nil && !strings.Contains(err.Error(), row.err) {
				t.Errorf("Wake = %v; want %q", err, row.err)
			}
			if asked := server.requests(); !slices.Equal(asked, row.asked) {
				t.Errorf("the server was asked %q; want %q", asked, row.asked)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "args"))
			want := ""
			if row.queued {
				want = "queue\n--thread=" + threadOne + "\n--message=-hello\nthere\n"
			}
			if string(raw) != want {
				t.Errorf("codex ran with %q, %v; want %q", raw, err, want)
			}
		})
	}
}

func writeRollout(t *testing.T, c *registry.Chat, lines string) {
	t.Helper()
	c.TranscriptPath = filepath.Join(c.Home, "rollout.jsonl")
	if err := os.WriteFile(c.TranscriptPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCodexPerformsThroughTheAppServer(t *testing.T) {
	const at = `{"threadId":"` + threadOne + `"}`
	running := map[string]string{"thread/turns/list": `{"data":[{"id":"u7","status":"inProgress"}]}`, "turn/interrupt": `{}`}
	list := `thread/turns/list {"itemsView":"notLoaded","limit":1,"threadId":"` + threadOne + `"}`
	command := func(text string) func(registry.Chat) error {
		return func(c registry.Chat) error { return Codex{}.Perform(context.Background(), c, "command", text) }
	}
	for _, row := range []struct {
		name    string
		run     func(registry.Chat) error
		answers map[string]string
		asked   []string
		noRoute string
	}{
		{"interrupt", func(c registry.Chat) error { return Codex{}.Interrupt(context.Background(), c) }, running, []string{list, `turn/interrupt {"threadId":"` + threadOne + `","turnId":"u7"}`}, ""},
		{"interrupt by the waker", func(c registry.Chat) error { return Codex{}.Perform(context.Background(), c, "interrupt", "") }, running, []string{list, `turn/interrupt {"threadId":"` + threadOne + `","turnId":"u7"}`}, ""},
		{"interrupt with no turn running", func(c registry.Chat) error { return Codex{}.Interrupt(context.Background(), c) }, map[string]string{"thread/turns/list": `{"data":[{"id":"u7","status":"completed"}]}`}, []string{list}, "codex cannot interrupt: thread/turns/list: no running turn"},
		{"retune effort alone", func(c registry.Chat) error { return Codex{}.Retune(context.Background(), c, "", "high") }, map[string]string{"thread/settings/update": `{}`}, []string{`thread/settings/update {"effort":"high","threadId":"` + threadOne + `"}`}, ""},
		{"rename", func(c registry.Chat) error { return Codex{}.Rename(context.Background(), c, "pier plan") }, map[string]string{"thread/name/set": `{}`}, []string{`thread/name/set {"name":"pier plan","threadId":"` + threadOne + `"}`}, ""},
		{"/compact", command("/compact"), map[string]string{"thread/compact/start": `{}`}, []string{"thread/compact/start " + at}, ""},
		{"/rename", command("/rename pier  plan"), map[string]string{"thread/name/set": `{}`}, []string{`thread/name/set {"name":"pier  plan","threadId":"` + threadOne + `"}`}, ""},
		{"/model with an effort", command("/model g-2 low"), map[string]string{"thread/settings/update": `{}`}, []string{`thread/settings/update {"effort":"low","model":"g-2","threadId":"` + threadOne + `"}`}, ""},
		{"/model with no name opens a picker", command("/model"), nil, nil, "codex cannot run /model: its app server has no request for this command"},
		{"a command only the screen knows", command("/status"), nil, nil, "codex cannot run /status: its app server has no request for this command"},
		{"an op it has none for", func(c registry.Chat) error { return Codex{}.Perform(context.Background(), c, "select", "") }, nil, nil, "codex cannot perform select: no in-process route"},
	} {
		home := shortDir(t)
		server := startAppServer(t, codexSharedSocket(home), row.answers)
		err := row.run(registry.Chat{ChatID: "c1", SessionID: threadOne, Home: home, State: registry.StateIdle})
		noRoute := new(ErrNoRoute)
		if row.noRoute == "" && err != nil || row.noRoute != "" && (!errors.As(err, &noRoute) || err.Error() != row.noRoute) {
			t.Errorf("%s: %v; want %q", row.name, err, row.noRoute)
		}
		if asked := server.requests(); !slices.Equal(asked, row.asked) {
			t.Errorf("%s: asked %q; want %q", row.name, asked, row.asked)
		}
		if _, err := os.Stat(filepath.Join(home, "session_index.jsonl")); !os.IsNotExist(err) {
			t.Errorf("%s: the index was written beside the server: %v", row.name, err)
		}
	}
}

// A screen crosschat starts takes a server of its own unless an argument forbids it.
func TestCodexScreenRunsOnItsOwnServer(t *testing.T) {
	Self = "/opt/crosschat"
	t.Cleanup(func() { Self = "" })
	const own = "/opt/crosschat codex-screen -- "
	for _, row := range []struct {
		args []string
		want string
	}{
		{nil, own + "codex -C /w --no-daemon"},
		{[]string{"-ck=v", "--sandbox=read-only", "--yolo"}, own + "codex -C /w --no-daemon -ck=v --sandbox=read-only --yolo"},
		{[]string{"--no-daemon"}, own + "codex -C /w --no-daemon"},
		{[]string{"-c", "sandbox_workspace_write.writable_roots=[]"}, "codex -C /w --no-daemon -c sandbox_workspace_write.writable_roots=[]"},
		{[]string{"--add-dir", "/x"}, "codex -C /w --no-daemon --add-dir /x"},
		{[]string{"-p", "work"}, "codex -C /w --no-daemon -p work"},
		{[]string{"--remote", "ws://x"}, "codex -C /w --remote ws://x"},
		{[]string{"--dangerously-bypass-hook-trust"}, own + "codex -C /w --no-daemon --dangerously-bypass-hook-trust"},
		{[]string{"resumed"}, own + "codex resume " + threadOne + " --no-daemon"},
		{[]string{"resumed", "--dangerously-bypass-hook-trust"}, "codex resume " + threadOne + " --no-daemon --dangerously-bypass-hook-trust"},
	} {
		session, args := registry.PendingSession("c1"), row.args
		if len(args) > 0 && args[0] == "resumed" {
			session, args = threadOne, args[1:]
		}
		cmd, err := Codex{}.Interactive(registry.Chat{SessionID: session, Directory: "/w"}, launch.Spec{Args: args}, "")
		if got := strings.Join(cmd.Argv, " "); err != nil || got != row.want {
			t.Errorf("%q: %q, %v; want %q", row.args, got, err, row.want)
		}
	}
}

func TestCodexRequestThatNeverWentOutIsNotInDoubt(t *testing.T) {
	socket := codexSharedSocket(shortDir(t))
	startAppServer(t, socket, nil)
	s, err := codexDial(context.Background(), socket)
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	err = s.call(context.Background(), "turn/start", nil, nil)
	if err == nil || errors.Is(err, terminal.ErrUnconfirmed) {
		t.Fatalf("call on a closed connection = %v; want a plain error", err)
	}
}

func TestCodexOrphansAreServersWithNoWrapperAndNoScreen(t *testing.T) {
	server := func(pid int, sock string) proc.Process {
		return proc.Process{PID: pid, Args: []string{"codex", "app-server", "--listen", "unix://" + sock}}
	}
	procs := []proc.Process{
		server(1, "/s/crosschat-1.sock"),
		server(2, "/s/crosschat-2.sock"),
		{PID: 3, Args: []string{"codex", "--remote", "unix:///s/crosschat-2.sock"}},
		server(4, "/s/crosschat-4.sock"),
		server(5, "/s/other.sock"),
	}
	var got []int
	for _, p := range codexOrphans(procs, func(pid int) bool { return pid != 4 }) {
		got = append(got, p.PID)
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("orphans = %v; want [1]: 2 has a screen, 4 a wrapper, 5 is not ours", got)
	}
}

// fakeServerVar makes the test binary play `codex app-server` (TestMain).
const fakeServerVar = "FAKE_CODEX_APP_SERVER"

func playAppServer() {
	a := &appServer{}
	if _, err := a.listen(codexListen(os.Args)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(os.Getenv(fakeServerVar), []byte(strings.Join(os.Args[1:], " ")+"\n"+os.Getenv(codexScreenVar)), 0o600); err != nil {
		os.Exit(1)
	}
	time.Sleep(time.Minute) // the wrapper ends it
}

func TestRunCodexScreenEndsBothHalvesTogether(t *testing.T) {
	t.Setenv("LC_ALL", "C") // in UTF-8, macOS's pkill and pgrep fail on any process whose arguments are not
	const leaveShell = `printf '{"path":"/bin/sh","argv":["-sh"],"env":["A=1"],"dir":"/"}' >"$CROSSCHAT_SCREEN_THEN"`
	for _, row := range []struct {
		name   string
		server string // the shell line of `codex app-server`
		screen string // of the screen
		args   []string
		code   int
		out    string // {sock} is the socket
		said   string // the server's command line and environment
		leads  bool   // the wrapper leads its terminal
		next   string // what it became after the screen
	}{
		{"the screen ends", `FAKE exec "$SELF" "$@"`, `echo "$@"; exit 7`, []string{"resume", "T", "--no-daemon", "-c", "k=v", "-m", "g", "--", "--hi"}, 7,
			"resume T --remote unix://{sock} -c k=v -m g -- --hi\n", "-c k=v app-server --listen unix://{sock}\n" + `["resume","T","--no-daemon","-c","k=v","-m","g","--","--hi"]`, false, ""},
		{"the server is stopped", `FAKE exec "$SELF" "$@"`, `trap 'echo ended; exit 0' TERM; pkill -f -- "--listen $2"; for i in $(seq 100); do sleep 0.05; done`, []string{"--no-daemon"}, 0, "ended\n", "app-server --listen unix://{sock}\n" + `["--no-daemon"]`, false, ""},
		{"no server", `echo no such command >&2; exit 2`, `echo "$@"`, []string{"--no-daemon"}, 0, "--no-daemon\n", "", false, ""},
		{"a clean end hands the terminal over", `exit 2`, leaveShell + `; exit 0`, []string{"--no-daemon"}, 0, "", "", true, "/bin/sh [-sh] [A=1] in /"},
		{"a failed screen hands nothing over", `exit 2`, leaveShell + `; exit 3`, []string{"--no-daemon"}, 3, "", "", true, ""},
		{"a terminal of another process is not handed over", `exit 2`, `echo "then=$CROSSCHAT_SCREEN_THEN"`, []string{"--no-daemon"}, 0, "then=\n", "", false, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := shortDir(t)
			t.Setenv("CROSSCHAT_STATE", filepath.Join(dir, "s"))
			said := filepath.Join(dir, "said")
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			body := "#!/bin/sh\nSELF='" + self + "'\ncase \" $* \" in *' app-server '*) " + strings.Replace(row.server, "FAKE", fakeServerVar+"="+said, 1) + ";; *) " + row.screen + ";; esac\n"
			codex := filepath.Join(dir, "codex")
			if err := testjail.WriteExecutable(codex, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			leads, become := codexLeads, codexBecome
			t.Cleanup(func() { codexLeads, codexBecome = leads, become })
			codexLeads = func() bool { return row.leads }
			next := ""
			codexBecome = func(path string, argv, env []string) error {
				dir, err := os.Getwd()
				next = fmt.Sprintf("%s %v %v in %s", path, argv, env, dir)
				return err
			}
			t.Chdir(dir)
			var out strings.Builder
			code, err := RunCodexScreen(context.Background(), append([]string{codex}, row.args...), strings.NewReader(""), &out, os.Stderr)
			sock := filepath.Join(dir, "s", "codex", fmt.Sprintf("crosschat-%d.sock", os.Getpid()))
			fill := func(s string) string { return strings.ReplaceAll(s, "{sock}", sock) }
			if err != nil || code != row.code || out.String() != fill(row.out) {
				t.Errorf("RunCodexScreen = %d, %v, printed %q; want %d, %q", code, err, out.String(), row.code, fill(row.out))
			}
			if next != row.next {
				t.Errorf("after the screen the wrapper became %q; want %q", next, row.next)
			}
			if raw, _ := os.ReadFile(said); string(raw) != fill(row.said) {
				t.Errorf("the server ran as %q; want %q", raw, fill(row.said))
			}
			if _, err := os.Stat(sock); !os.IsNotExist(err) {
				t.Errorf("the socket stands after the screen: %v", err)
			}
			pgrep := exec.Command("pgrep", "-f", "--", "--listen unix://"+sock)
			if err := pgrep.Run(); pgrep.ProcessState.ExitCode() != 1 { // 1: none found
				t.Errorf("the server of %s outlived the screen, or could not be looked for: %v", sock, err)
			}
		})
	}
}

// The server of one chat's screen is that chat's process, read by the
// screen's own command line; the screen half is no second chat.
func TestCodexOwnServerIsTheChatsProcess(t *testing.T) {
	server := []string{"codex", "-c", "k=v", "app-server", "--listen", "unix:///s/codex/crosschat-9.sock"}
	screen := func(args string) map[string]string { return map[string]string{codexScreenVar: args} }
	if (Codex{}).SharedServer(proc.Process{Args: server}) || !(Codex{}).SharedServer(proc.Process{Args: []string{"codex", "app-server", "--listen", "unix://"}}) {
		t.Error("SharedServer: want a chat's own server no, the background one yes")
	}
	environmentOf = func(int) (map[string]string, error) {
		return screen(`["resume","` + threadOne + `","--no-daemon"]`), nil
	}
	t.Cleanup(func() { environmentOf = proc.Env })
	if got := (Codex{}).Resumed(proc.Process{PID: 9, Args: server}); got != threadOne {
		t.Errorf("Resumed = %q; want %q", got, threadOne)
	}
	for _, row := range []struct {
		name, env string
		args      []string
		session   string
		launch    []string
		err       error
	}{
		{"resumed", `["resume","` + threadOne + `","--no-daemon","-c","k=v"]`, server, threadOne, []string{"--no-daemon", "-c", "k=v"}, nil},
		{"fresh", `["-C","/w","--no-daemon"]`, server, "", []string{"--no-daemon"}, ErrNoSession},
		{"no word of its screen", ``, server, "", nil, ErrNotAChat},
		{"the screen half", ``, []string{"codex", "resume", threadOne, "--remote", "unix:///s/codex/crosschat-9.sock"}, "", nil, ErrNotAChat},
	} {
		p := here(t, t.TempDir(), "/w", row.args...)
		p.Env[codexScreenVar] = row.env
		if row.name == "fresh" { // told by the files it writes on Linux, by its home's threads elsewhere
			p.Env["CODEX_HOME"] = t.TempDir()
		}
		got, err := Codex{}.Adopt(p)
		if !errors.Is(err, row.err) || (err != nil) != (row.err != nil) || got.Event.SessionID != row.session || !slices.Equal(got.Launch.Args, row.launch) {
			t.Errorf("%s: session %q, launch %q, %v; want %q, %q, %v", row.name, got.Event.SessionID, got.Launch.Args, err, row.session, row.launch, row.err)
		}
	}
}

// A screen of the home's background server names its thread before any prompt
// only when that server holds one that fits.
func TestCodexAdoptAsksTheBackgroundServerForAFreshThread(t *testing.T) {
	now := time.Now().Unix()
	for _, row := range []struct {
		name, cwd string
		created   int64
		rollout   bool
		both      bool
		want      string
	}{
		{"its one thread", "/w", now, false, false, threadOne},
		{"of another folder", "/other", now, false, false, ""},
		{"older than the screen", "/w", now - 24*3600, false, false, ""},
		{"prompted already", "/w", now, true, false, ""},
		{"two of them", "/w", now, false, true, ""},
	} {
		home := shortDir(t)
		path := filepath.Join(home, "none.jsonl")
		if row.rollout {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		loaded := `{"data":["` + threadOne + `"]}`
		if row.both {
			loaded = `{"data":["` + threadOne + `","` + threadTwo + `"]}`
		}
		startAppServer(t, codexSharedSocket(home), map[string]string{"thread/loaded/list": loaded,
			"thread/read " + threadOne: read(threadOne, "", row.cwd, path, row.created), "thread/read " + threadTwo: read(threadTwo, "", row.cwd, path, row.created)})
		p := here(t, home, "/w", "codex")
		p.Env["CODEX_HOME"] = home
		got, err := Codex{}.Adopt(p)
		if got.Event.SessionID != row.want || (row.want == "") != errors.Is(err, ErrNoSession) || row.want != "" && err != nil {
			t.Errorf("%s: session %q, %v; want %q", row.name, got.Event.SessionID, err, row.want)
		}
	}
}
