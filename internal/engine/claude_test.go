package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeServerVar) != "" {
		playAppServer()
		return
	}
	os.Exit(testjail.Run(m))
}

// writeSession writes {home}/sessions/{pid}.json with body.
func writeSession(t *testing.T, home string, pid int, body string) {
	t.Helper()
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeHostIsTheNearestAncestorWithASessionsFileOrNoShell(t *testing.T) {
	home := t.TempDir()
	writeSession(t, home, 300, `{"sessionId":"s"}`)
	writeSession(t, home, 400, `{"sessionId":"t"}`)
	shell := []string{"/bin/sh", "-c", "crosschat hook claude"}
	chain := []proc.Process{{PID: 100, Args: shell}, {PID: 300}, {PID: 400}}
	for _, tc := range []struct {
		name      string
		ancestors []proc.Process
		want      int
		err       string
	}{
		{"nearest with a file", chain, 300, ""},
		{"none has a file: the direct parent", []proc.Process{{PID: 100}, {PID: 200}}, 100, ""},
		{"a headless claude -p under an interactive chat is its own host",
			[]proc.Process{{PID: 150, Args: []string{"/v/2.1.353", "-p"}}, {PID: 300}}, 150, ""},
		{"a login shell is passed over", []proc.Process{{PID: 100, Args: []string{"-zsh"}}, {PID: 400}}, 400, ""},
		{"no parent", nil, 0, "claude host: this process has no parent"},
	} {
		got, err := Claude{}.Host(tc.ancestors, home)
		if got.PID != tc.want || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("%s: Host = %d, %v; want %d, %q", tc.name, got.PID, err, tc.want, tc.err)
		}
	}
}

func TestClaudeRefreshReadsTheSessionsFile(t *testing.T) {
	home := t.TempDir()
	base := registry.Chat{ChatID: "c1", SessionID: "s1", Home: home, HostPID: 500, HostStart: "x", State: registry.StateIdle, Wake: "/w"}
	busy := base
	busy.State = registry.StateBusy
	named := base
	named.Name, named.NameSource = "alpha", "user"
	for _, tc := range []struct {
		name string
		file string // "" = no sessions file
		chat registry.Chat
		want registry.Event
	}{
		{"no file: no change", "", base, registry.Event{}},
		{"same state and socket: no change", `{"sessionId":"s1","status":"idle","messagingSocketPath":"/w"}`, base, registry.Event{}},
		{"derived name is not taken", `{"sessionId":"s1","name":"derived-x","nameSource":"derived","status":"idle","messagingSocketPath":"/w"}`, base, registry.Event{}},
		{"busy", `{"sessionId":"s1","status":"busy","messagingSocketPath":"/w"}`, base,
			registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "s1", HostPID: 500, HostStart: "x", Home: home, Wake: "/w", State: "busy"}},
		{"a finished turn with a background shell is idle", `{"sessionId":"s1","status":"shell","messagingSocketPath":"/w"}`, busy,
			registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "s1", HostPID: 500, HostStart: "x", Home: home, Wake: "/w", State: "idle"}},
		{"an unknown status changes no state", `{"sessionId":"s1","status":"other","messagingSocketPath":"/w"}`, busy, registry.Event{}},
		{"user name", `{"sessionId":"s1","name":"alpha","nameSource":"user","status":"idle","messagingSocketPath":"/w"}`, base,
			registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "s1", HostPID: 500, HostStart: "x", Home: home, Wake: "/w", State: "idle", Name: "alpha", NameSource: "user"}},
		{"same user name: no change", `{"sessionId":"s1","name":"alpha","nameSource":"user","status":"idle","messagingSocketPath":"/w"}`, named, registry.Event{}},
		{"new socket", `{"sessionId":"s1","status":"idle","messagingSocketPath":"/w2"}`, base,
			registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "s1", HostPID: 500, HostStart: "x", Home: home, Wake: "/w2", State: "idle"}},
		{"waiting names what for", `{"sessionId":"s1","status":"waiting","waitingFor":"permission prompt","messagingSocketPath":"/w"}`, base,
			registry.Event{Kind: registry.Refresh, Engine: "claude", SessionID: "s1", HostPID: 500, HostStart: "x", Home: home, Wake: "/w", State: "waiting", WaitingFor: "permission prompt"}},
		{"another session: an unreported clear", `{"sessionId":"s2","status":"busy","messagingSocketPath":"/w"}`, base,
			registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "s2", Source: "clear", HostPID: 500, HostStart: "x", Home: home, Wake: "/w"}},
	} {
		os.RemoveAll(filepath.Join(home, "sessions"))
		if tc.file != "" {
			writeSession(t, home, 500, tc.file)
		}
		got, err := Claude{}.Refresh(context.Background(), tc.chat)
		if err != nil || got != tc.want {
			t.Errorf("%s: Refresh = %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	writeSession(t, home, 500, `{not json`)
	if _, err := (Claude{}).Refresh(context.Background(), base); err == nil {
		t.Errorf("Refresh(malformed sessions file) = nil error; want one")
	}
}

// Wake returns with the frame written; the connection behind it stays open
// until the receiver closes it or wakeLinger passes, and Linger waits for that.
func TestClaudeWakeWritesOneUserFrameToTheSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer func(d time.Duration) { wakeLinger = d }(wakeLinger)
	within := func(what string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("not within 10s: %s", what)
		}
	}
	for _, row := range []struct {
		name          string
		linger        time.Duration
		receiverClose bool
	}{{"the receiver closes", time.Hour, true}, {"the receiver never closes", 400 * time.Millisecond, false}} {
		t.Run(row.name, func(t *testing.T) {
			wakeLinger = row.linger
			sent := make(chan error, 1)
			go func() {
				sent <- Claude{}.Wake(context.Background(), registry.Chat{ChatID: "c1", Wake: socket}, "hello \"you\"")
			}()
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			within("Wake returns while the receiver holds the connection", sent)
			lingered := make(chan error, 1)
			go func() { Linger(); lingered <- nil }()
			reader := bufio.NewReader(conn)
			line, err := reader.ReadString('\n')
			if want := `{"message":{"content":"hello \"you\"","role":"user"},"type":"user"}` + "\n"; err != nil || line != want {
				t.Fatalf("frame = %q, %v; want %q", line, err, want)
			}
			if row.receiverClose {
				// Claude Code verifies the sender on the open connection.
				if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
					t.Fatal(err)
				}
				if _, err := reader.ReadByte(); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("after the frame the sender hung up or wrote (err %v); want it connected and silent", err)
				}
				if len(lingered) != 0 {
					t.Fatal("Linger returned with the connection open")
				}
				conn.Close()
			} else if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatalf("after wakeLinger the receiver read %v; want EOF", err)
			}
			within("Linger returns once the connection is closed", lingered)
		})
	}

	// A receiver that reads nothing leaves the frame unwritten: that is no delivery.
	short, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = Claude{}.Wake(short, registry.Chat{ChatID: "c1", Wake: socket}, strings.Repeat("x", 1<<20))
	if !errors.Is(err, os.ErrDeadlineExceeded) || !strings.HasPrefix(err.Error(), "claude wake of chat c1: write "+socket+": ") {
		t.Errorf("Wake of a receiver that reads nothing = %v; want its write timed out", err)
	}

	for _, tc := range []struct {
		name, wake, env, err string
	}{
		{"no socket anywhere", "", "", "claude wake of chat c1: no messaging socket recorded"},
		{"env socket absent", "", filepath.Join(dir, "gone"), "claude wake of chat c1: dial unix " + filepath.Join(dir, "gone") + ": connect: no such file or directory"},
	} {
		t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", tc.env)
		err := Claude{}.Wake(context.Background(), registry.Chat{ChatID: "c1", Wake: tc.wake}, "x")
		if err == nil || err.Error() != tc.err {
			t.Errorf("%s: Wake error = %v; want %q", tc.name, err, tc.err)
		}
	}
}

func TestClaudeCallerNamesTheHostsChat(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	host := proc.Process{PID: os.Getpid(), Start: start}

	if _, err := (Claude{}).Caller(ctx, reg, host, nil, nil); err == nil {
		t.Fatal("Caller with no chat and no sessions file = nil error; want one")
	}
	writeSession(t, home, host.PID, `{"sessionId":"adopted","name":"beta","nameSource":"user","messagingSocketPath":"/sock"}`)
	adopted, err := Claude{}.Caller(ctx, reg, host, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adopted.SessionID != "adopted" || adopted.Name != "beta" || adopted.NameSource != "user" || adopted.Wake != "/sock" || adopted.HostPID != host.PID || adopted.HostStart != start || adopted.Home != home {
		t.Fatalf("adopted caller = %+v; want session adopted, name beta (user), socket /sock, host %d/%s, home %s", adopted, host.PID, start, home)
	}
	again, err := Claude{}.Caller(ctx, reg, host, nil, nil)
	if err != nil || again.ChatID != adopted.ChatID {
		t.Fatalf("second Caller = %+v, %v; want chat %s from the registry", again, err, adopted.ChatID)
	}
}

func TestClaudeLauncherCommandLines(t *testing.T) {
	const id = "01a29966-5e24-7c02-b0ec-b3c051c34cdd"
	pending := registry.Chat{ChatID: id, SessionID: registry.PendingSession(id), Name: "worker", Model: "haiku", Effort: "low"}
	resumed := registry.Chat{ChatID: id, SessionID: "s1"}
	spec := launch.Spec{Bin: "/opt/claude", Args: []string{"--add-dir", "/x"}}
	c := Claude{}
	for _, row := range []struct {
		name string
		run  func() (terminal.Command, error)
		want string
	}{
		{"new", func() (terminal.Command, error) { return c.Interactive(pending, spec, "") }, "/opt/claude --session-id " + id + " -n worker --model haiku --effort low --add-dir /x"},
		{"new with arguments of its first start", func() (terminal.Command, error) {
			return c.Interactive(pending, launch.Spec{Args: []string{"--add-dir", "/x"}, First: []string{"--model=opus", "-debug me", "--", "-c"}}, "")
		}, "claude --session-id " + id + " -n worker --model haiku --effort low --add-dir /x --model=opus -debug me -- -c"},
		{"told to resume", func() (terminal.Command, error) {
			return c.Interactive(pending, launch.Spec{First: []string{"--fork-session", "--resume", "s9"}}, "")
		}, "claude -n worker --model haiku --effort low --fork-session --resume s9"},
		{"told to open the resume picker", func() (terminal.Command, error) {
			return c.Interactive(pending, launch.Spec{First: []string{"-r"}}, "")
		}, "claude -n worker --model haiku --effort low -r"},
		{"told to continue", func() (terminal.Command, error) {
			return c.Interactive(pending, launch.Spec{First: []string{"-c"}}, "")
		}, "claude -n worker --model haiku --effort low -c"},
		{"given a session id", func() (terminal.Command, error) {
			return c.Interactive(pending, launch.Spec{First: []string{"--session-id=s9"}}, "")
		}, "claude -n worker --model haiku --effort low --session-id=s9"},
		{"new with a prompt", func() (terminal.Command, error) { return c.Interactive(pending, launch.Spec{}, "-hi") }, "claude --session-id " + id + " -n worker --model haiku --effort low -- -hi"},
		{"resume", func() (terminal.Command, error) { return c.Interactive(resumed, spec, "") }, "/opt/claude --resume s1 --add-dir /x"},
		{"resume with a prompt", func() (terminal.Command, error) { return c.Interactive(resumed, spec, "hi") }, "/opt/claude --resume s1 --add-dir /x -- hi"},
		{"first turn", func() (terminal.Command, error) { return c.Turn(pending, spec, "do it") }, "/opt/claude -p --output-format json --session-id " + id + " -n worker --model haiku --effort low --add-dir /x -- do it"},
		{"next turn", func() (terminal.Command, error) { return c.Turn(resumed, spec, "again") }, "/opt/claude -p --output-format json --resume s1 --add-dir /x -- again"},
		{"empty turn", func() (terminal.Command, error) { return c.Turn(resumed, spec, "") }, "error: claude turn: no text"},
		{"fork", func() (terminal.Command, error) { return c.Fork(resumed, pending, spec, false, "") }, "/opt/claude --resume s1 --fork-session --session-id " + id + " -n worker --model haiku --effort low --add-dir /x"},
		{"headless fork", func() (terminal.Command, error) { return c.Fork(resumed, pending, spec, true, "go") }, "/opt/claude -p --output-format json --resume s1 --fork-session --session-id " + id + " -n worker --model haiku --effort low --add-dir /x -- go"},
		{"fork of a pending chat", func() (terminal.Command, error) { return c.Fork(pending, pending, spec, false, "") }, "error: claude cannot fork " + id + ": it has no session yet"},
	} {
		cmd, err := row.run()
		got := strings.Join(cmd.Argv, " ")
		if err != nil {
			got = "error: " + err.Error()
		}
		if got != row.want {
			t.Errorf("%s: %q; want %q", row.name, got, row.want)
		}
	}
}

func TestClaudeTurnResult(t *testing.T) {
	for _, row := range []struct {
		name, stdout                       string
		session, answer, turnError, errMsg string
	}{
		{"answer", `{"type":"result","subtype":"success","is_error":false,"result":"pong","session_id":"s1"}`, "s1", "pong", "", ""},
		{"error", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"","session_id":"s1"}`, "s1", "", "error_during_execution", ""},
		{"error text", `{"is_error":true,"result":"Not logged in","session_id":"s1"}`, "s1", "", "Not logged in", ""},
		{"malformed", `oops`, "", "", "", "claude turn result: invalid character 'o' looking for beginning of value"},
	} {
		s, a, te, err := Claude{}.TurnResult([]byte(row.stdout))
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if s != row.session || a != row.answer || te != row.turnError || msg != row.errMsg {
			t.Errorf("%s: TurnResult = %q %q %q %q; want %q %q %q %q", row.name, s, a, te, msg, row.session, row.answer, row.turnError, row.errMsg)
		}
	}
}

// fakeModule plays the function-hook module on a messaging socket: it reads
// one frame, sends its content line on got and, unless answer is nil, writes
// answer to the op's ack file.
func fakeModule(t *testing.T, socket string, answer *string, got chan<- string) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			got <- "accept: " + err.Error()
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			got <- "read: " + err.Error()
			return
		}
		var frame struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			got <- "frame: " + err.Error()
			return
		}
		var op claudeOp
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame.Message.Content, claudeOpPrefix)), &op); err != nil {
			got <- "op: " + err.Error()
			return
		}
		if answer != nil {
			if err := os.WriteFile(op.Ack, []byte(*answer), 0o600); err != nil {
				got <- "ack: " + err.Error()
				return
			}
		}
		// the ack path is random: report it as a fixed token
		got <- strings.Replace(frame.Message.Content, op.Ack, "{ack}", 1)
	}()
}

func TestClaudePerformSendsAnOpFrameAndReadsTheModulesAnswer(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CROSSCHAT_STATE", filepath.Join(dir, "state"))
	defer func(was time.Duration) { claudeAckWait = was }(claudeAckWait)
	claudeAckWait = 300 * time.Millisecond
	str := func(s string) *string { return &s }

	started := time.Now().Add(-time.Minute)
	hostStart := strconv.FormatFloat(float64(started.UnixNano())/1e9, 'f', 6, 64)
	for i, tc := range []struct {
		name, marker, kind, arg string // marker: none, fresh, older (without its command one), stale (older than the host), foreign (another socket's path)
		answer                  *string
		frame, err              string
	}{
		{"module not loaded", "none", "rename", "x", nil, "", "claude cannot perform rename: the function-hook module is not loaded in this chat (Claude Code 2.1.287 or later loads it at a chat's start)"},
		{"marker of an earlier process", "stale", "rename", "x", nil, "", "claude cannot perform rename: the function-hook module is not loaded in this chat (Claude Code 2.1.287 or later loads it at a chat's start)"},
		{"marker naming another socket", "foreign", "rename", "x", nil, "", "claude cannot perform rename: the function-hook module is not loaded in this chat (Claude Code 2.1.287 or later loads it at a chat's start)"},
		{"op the module lacks", "fresh", "select", "", nil, "", "claude cannot perform select: no in-process route"},
		{"done", "fresh", "rename", "new name", str(`{"error":""}`), `crosschat-op {"kind":"rename","arg":"new name","ack":"{ack}"}`, ""},
		{"refused", "fresh", "retune", `{"model":"nope"}`, str(`{"error":"model nope unknown"}`), `crosschat-op {"kind":"retune","arg":"{\"model\":\"nope\"}","ack":"{ack}"}`, "claude op retune of chat c1: model nope unknown"},
		{"a command", "fresh", "command", "/compact all", str(`{"error":""}`), `crosschat-op {"kind":"command","arg":"/compact all","ack":"{ack}"}`, ""},
		{"a command refused", "fresh", "command", "/nope", str(`{"error":"/nope: unknown"}`), `crosschat-op {"kind":"command","arg":"/nope","ack":"{ack}"}`, "claude cannot run /nope: /nope: unknown"},
		{"a command unanswered", "fresh", "command", "/nope", nil, `crosschat-op {"kind":"command","arg":"/nope","ack":"{ack}"}`, "sent, not confirmed: claude op command of chat c1: the function-hook module did not answer in 300ms"},
		{"a command to a module that takes none", "older", "command", "/compact", nil, "", "claude cannot run /compact: this chat's function-hook module is older than commands"},
		{"no answer", "fresh", "stop", "", nil, `crosschat-op {"kind":"stop","arg":"","ack":"{ack}"}`, "claude op stop of chat c1: the function-hook module did not answer in 300ms"},
	} {
		socket := filepath.Join(dir, fmt.Sprintf("%d.sock", i))
		marker := filepath.Join(dir, "state", "claude-module", fmt.Sprintf("socket-%d.sock", i))
		if tc.marker != "none" {
			body := socket
			if tc.marker == "foreign" {
				body = filepath.Join(dir, "other.sock")
			}
			if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.marker == "stale" {
				if err := os.Chtimes(marker, started.Add(-time.Second), started.Add(-time.Second)); err != nil {
					t.Fatal(err)
				}
			}
		}
		commands := filepath.Join(filepath.Dir(marker), fmt.Sprintf("command-%d.sock", i))
		if tc.marker == "fresh" {
			if err := os.WriteFile(commands, []byte(socket), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got := make(chan string, 1)
		if tc.frame != "" {
			fakeModule(t, socket, tc.answer, got)
		}
		err := Claude{}.Perform(context.Background(), registry.Chat{ChatID: "c1", Wake: socket, HostStart: hostStart}, tc.kind, tc.arg)
		if gotErr := fmt.Sprint(err); (tc.err == "" && err != nil) || (tc.err != "" && gotErr != tc.err) {
			t.Errorf("%s: Perform error = %v; want %q", tc.name, err, tc.err)
		}
		if err := errors.Join(os.RemoveAll(marker), os.RemoveAll(commands)); err != nil {
			t.Fatal(err)
		}
		if tc.frame == "" {
			continue
		}
		select {
		case line := <-got:
			if line != tc.frame {
				t.Errorf("%s: frame content = %q; want %q", tc.name, line, tc.frame)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: no frame read within 5s", tc.name)
		}
	}
	left, err := os.ReadDir(filepath.Join(dir, "state", "claude-module"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("ack files left in %s = %d; want 0: an answered op removes its ack", filepath.Join(dir, "state", "claude-module"), len(left))
	}
}

func TestClaudeRetuneRefusesBeforeAnyRoute(t *testing.T) {
	for _, tc := range []struct{ model, effort, err string }{
		{"", "", "claude retune: no model or effort"},
		{"opus 4", "", `claude retune: "opus 4" is no model or effort name`},
		{"", "high\n/exit", `claude retune: "high\n/exit" is no model or effort name`},
		{"opus", "high", "claude cannot retune chat c1: it has no running screen"},
	} {
		err := Claude{}.Retune(context.Background(), registry.Chat{ChatID: "c1"}, tc.model, tc.effort)
		if fmt.Sprint(err) != tc.err {
			t.Errorf("Retune(%q, %q) error = %v; want %q", tc.model, tc.effort, err, tc.err)
		}
	}
}

// A stored chat takes the title record Claude's own /rename writes, on a line
// of its own though the last one was cut; one with no transcript is told so.
func TestClaudeRenamesAStoredChatInItsTranscript(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "projects", "-work", "s-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"user"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := registry.Chat{ChatID: "c1", Engine: "claude", SessionID: "s-1", Home: home, State: registry.StateEnded}
	for _, name := range []string{"one", "two (before --new)"} {
		if err := (Claude{}).Rename(context.Background(), c, name); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	want := `{"type":"user"}` + "\n" + `{"customTitle":"one","sessionId":"s-1","type":"custom-title"}` + "\n" +
		`{"customTitle":"two (before --new)","sessionId":"s-1","type":"custom-title"}` + "\n"
	if err != nil || string(got) != want {
		t.Fatalf("transcript = %q, %v; want %q", got, err, want)
	}
	c.SessionID = "s-2"
	var noRoute *ErrNoRoute
	if err := (Claude{}).Rename(context.Background(), c, "x"); !errors.As(err, &noRoute) {
		t.Fatalf("Rename without a transcript = %v; want ErrNoRoute", err)
	}
}
