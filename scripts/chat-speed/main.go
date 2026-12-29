//go:build linux

// Command chat-speed measures what crosschat costs a machine full of chats:
// it starts N fake Claude Code processes, each with a real `crosschat mcp`
// child of the binary under test, in a scratch home and state directory, and
// writes one ledger row per metric. No model runs. Several binaries are
// measured in turn within each run, so machine load falls on all alike.
//
//	go run ./scripts/chat-speed -bins old=/path/a,new=/path/b [-chats 5,25,100] [-runs 2] [-idle 30s] [-messages 15] [-ledger FILE]
//
// Metrics: idle_cpu_ms_per_60s (all MCP children together), rss_mb_each,
// received_ms_p50 and delivered_ms_p50 (from the message's created_at to the
// receiver's socket, and to the sending call's end with it marked delivered), and for hook, ls and whoami the
// least wall time and the median CPU time of one process.
// Linux only: per-process CPU is read from /proc.
package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

func main() {
	if len(os.Args) == 5 && os.Args[1] == "host" {
		check(host(os.Args[2], os.Args[3], os.Args[4]))
		return
	}
	bins := flag.String("bins", "", "label=path of each crosschat binary, comma-separated")
	counts := flag.String("chats", "5,25,100", "numbers of chats")
	runs := flag.Int("runs", 2, "runs of each binary at each number")
	idle := flag.Duration("idle", 30*time.Second, "how long the chats are watched at rest")
	messages := flag.Int("messages", 15, "messages sent, one at a time")
	ledger := flag.String("ledger", "", "file the rows are added to, else standard output")
	flag.Parse()
	out := io.Writer(os.Stdout)
	if *ledger != "" {
		f, err := os.OpenFile(*ledger, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		check(err)
		defer f.Close()
		if at, err := f.Seek(0, io.SeekEnd); err == nil && at == 0 {
			fmt.Fprintln(f, "version\tscenario\trun\tmetric\tvalue")
		}
		out = io.MultiWriter(os.Stdout, f)
	}
	for run := 1; run <= *runs; run++ {
		for _, count := range strings.Split(*counts, ",") {
			n, err := strconv.Atoi(count)
			check(err)
			for _, bin := range strings.Split(*bins, ",") {
				label, path, ok := strings.Cut(bin, "=")
				if !ok {
					check(fmt.Errorf("-bins %q: want label=path", bin))
				}
				m, err := measure(path, n, *idle, *messages)
				check(err)
				for _, r := range m {
					fmt.Fprintf(out, "%s\t%d chats\t%d\t%s\t%.2f\n", label, n, run, r.name, r.value)
				}
			}
		}
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "chat-speed:", err)
		os.Exit(1)
	}
}

type metric struct {
	name  string
	value float64
}

// reply is one line a fake chat writes: what a hook or whoami took, or the
// moment a frame came in on its socket.
type reply struct {
	MCP     int     `json:"mcp,omitempty"`
	Wall    float64 `json:"wall,omitempty"` // ms
	CPU     float64 `json:"cpu,omitempty"`  // ms
	Frame   string  `json:"frame,omitempty"`
	FrameAt int64   `json:"frame_at,omitempty"` // Unix ms
	Error   string  `json:"error,omitempty"`
}

type chat struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	mcp     int
	answers chan reply
	frames  chan reply
}

func (c *chat) ask(line string) (reply, error) {
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		return reply{}, err
	}
	select {
	case r, ok := <-c.answers:
		if !ok {
			return r, fmt.Errorf("the fake chat ended at %q", line)
		}
		if r.Error != "" {
			return r, fmt.Errorf("%q: %s", line, r.Error)
		}
		return r, nil
	case <-time.After(time.Minute):
		return reply{}, fmt.Errorf("%q: no answer in a minute", line)
	}
}

func measure(bin string, n int, idle time.Duration, messages int) (out []metric, err error) {
	root, err := os.MkdirTemp("", "chat-speed-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + root, "CROSSCHAT_STATE=" + filepath.Join(root, "state"), "CLAUDE_CONFIG_DIR=" + filepath.Join(root, "claude"), "CROSSCHAT_WORKER_BIN=/usr/bin/true"}
	if err := os.MkdirAll(filepath.Join(root, "claude", "sessions"), 0o700); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var chats []*chat
	defer func() {
		for _, c := range chats {
			c.in.Close() // the fake chat stops its MCP child and ends
		}
		for _, c := range chats {
			c.cmd.Wait()
		}
	}()
	for i := range n {
		c := &chat{cmd: exec.Command(self, "host", bin, root, strconv.Itoa(i)), answers: make(chan reply), frames: make(chan reply, 100)}
		c.cmd.Env, c.cmd.Stderr = env, os.Stderr
		if c.in, err = c.cmd.StdinPipe(); err != nil {
			return nil, err
		}
		stdout, err := c.cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := c.cmd.Start(); err != nil {
			return nil, err
		}
		chats = append(chats, c)
		go func() {
			defer close(c.answers)
			for s := bufio.NewScanner(stdout); s.Scan(); {
				var r reply
				if json.Unmarshal(s.Bytes(), &r) != nil {
					r.Error = "not a reply: " + s.Text()
				}
				if r.Frame != "" {
					c.frames <- r
				} else {
					c.answers <- r
				}
			}
		}()
		// Start, one prompt and its answer: an idle chat with a history.
		for _, h := range []string{
			`{"hook_event_name":"SessionStart","source":"startup"`,
			`{"hook_event_name":"UserPromptSubmit","prompt":"` + strings.Repeat("prompt ", 200) + `"`,
			`{"hook_event_name":"Stop","last_assistant_message":"` + strings.Repeat("answer ", 600) + `"`,
		} {
			if _, err := c.ask("hook " + h + fmt.Sprintf(`,"session_id":"speed-%d","cwd":%q,"session_title":"speed-%d"}`, i, root, i)); err != nil {
				return nil, err
			}
		}
		r, err := c.ask("mcp")
		if err != nil {
			return nil, err
		}
		c.mcp = r.MCP
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, "state", "crosschat.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	add := func(name string, v float64) { out = append(out, metric{name, v}) }

	time.Sleep(4 * time.Second) // the children's own start is over
	before, err := cpuMS(chats)
	if err != nil {
		return nil, err
	}
	began := time.Now()
	time.Sleep(idle)
	after, err := cpuMS(chats)
	if err != nil {
		return nil, err
	}
	add("idle_cpu_ms_per_60s", (after-before)*60/time.Since(began).Seconds())
	rss, err := rssMB(chats)
	if err != nil {
		return nil, err
	}
	add("rss_mb_each", rss/float64(n))

	var received, delivered, callWall []float64
	for i := range messages {
		time.Sleep(rand.N(time.Second)) // any moment of the receiver's tick
		c := chats[i%n]
		text := fmt.Sprintf("speed message %d", i)
		wall, _, err := timed(exec.Command(bin, "call", "speed-"+strconv.Itoa(i%n), text), env)
		if err != nil {
			return nil, err
		}
		callWall = append(callWall, wall)
		var frame reply
		select {
		case frame = <-c.frames:
		case <-time.After(20 * time.Second):
			return nil, fmt.Errorf("message %d never came", i)
		}
		if !strings.Contains(frame.Frame, text) {
			return nil, fmt.Errorf("message %d: got %q", i, frame.Frame)
		}
		var created, done int64
		for deadline := time.Now().Add(20 * time.Second); done == 0; time.Sleep(20 * time.Millisecond) {
			if err := db.QueryRowContext(context.Background(), "SELECT created_at, delivered_at FROM message WHERE body = ?", text).Scan(&created, &done); err != nil {
				return nil, err
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("message %d never marked delivered", i)
			}
		}
		// The mark's own time may be the send's (an idle chat): what counts is when it could be read.
		received, delivered = append(received, float64(frame.FrameAt-created)), append(delivered, float64(time.Now().UnixMilli()-created))
	}
	if messages > 0 {
		add("received_ms_p50", median(received))
		add("received_ms_max", slices.Max(received))
		add("delivered_ms_p50", median(delivered))
		add("call_wall_ms_min", slices.Min(callWall))
	}

	const times = 25
	for _, probe := range []struct {
		name string
		run  func() (float64, float64, error)
	}{
		{"hook", func() (float64, float64, error) {
			r, err := chats[0].ask(`hook {"hook_event_name":"Stop","session_id":"speed-0","last_assistant_message":"done"}`)
			return r.Wall, r.CPU, err
		}},
		{"whoami", func() (float64, float64, error) {
			r, err := chats[0].ask("whoami")
			return r.Wall, r.CPU, err
		}},
		{"ls", func() (float64, float64, error) { return timed(exec.Command(bin, "ls"), env) }},
		{"version", func() (float64, float64, error) { return timed(exec.Command(bin, "version"), env) }},
	} {
		var walls, cpus []float64
		for range times {
			wall, cpu, err := probe.run()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", probe.name, err)
			}
			walls, cpus = append(walls, wall), append(cpus, cpu)
		}
		add(probe.name+"_wall_ms_min", slices.Min(walls))
		add(probe.name+"_cpu_ms_p50", median(cpus))
	}
	return out, nil
}

func median(v []float64) float64 {
	v = slices.Sorted(slices.Values(v))
	return v[len(v)/2]
}

// timed runs cmd to its end and returns its wall and CPU time in ms.
func timed(cmd *exec.Cmd, env []string) (wall, cpu float64, err error) {
	var errOut bytes.Buffer
	cmd.Env, cmd.Stderr = env, &errOut
	began := time.Now()
	if out, err := cmd.Output(); err != nil {
		return 0, 0, fmt.Errorf("%v: %w: %s%s", cmd.Args, err, out, errOut.String())
	}
	took := time.Since(began)
	return ms(took), ms(cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()), nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// cpuMS is the CPU time every MCP child's threads have used.
func cpuMS(chats []*chat) (float64, error) {
	var ns float64
	for _, c := range chats {
		tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/schedstat", c.mcp))
		if err != nil || len(tasks) == 0 {
			return 0, fmt.Errorf("the MCP child %d is gone", c.mcp)
		}
		for _, path := range tasks {
			raw, err := os.ReadFile(path)
			if err != nil {
				return 0, err
			}
			v, err := strconv.ParseFloat(strings.Fields(string(raw))[0], 64)
			if err != nil {
				return 0, err
			}
			ns += v
		}
	}
	return ns / 1e6, nil
}

func rssMB(chats []*chat) (float64, error) {
	var kb float64
	for _, c := range chats {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", c.mcp))
		if err != nil {
			return 0, err
		}
		_, rest, _ := strings.Cut(string(raw), "VmRSS:")
		v, err := strconv.ParseFloat(strings.Fields(rest)[0], 64)
		if err != nil {
			return 0, err
		}
		kb += v
	}
	return kb / 1024, nil
}

// host is one fake Claude Code process: its sessions file, its messaging
// socket, and the hooks, whoami and MCP child it is told to start on standard
// input. It ends with its input.
func host(bin, root, id string) error {
	lines := make(chan reply)
	go func() {
		out := json.NewEncoder(os.Stdout)
		for r := range lines {
			out.Encode(r)
		}
	}()
	socket := filepath.Join(root, "s"+id)
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() { // like Claude Code, it leaves the hanging up to the sender
				defer conn.Close()
				for s := bufio.NewScanner(conn); s.Scan(); {
					lines <- reply{Frame: s.Text(), FrameAt: time.Now().UnixMilli()}
				}
			}()
		}
	}()
	session, err := json.Marshal(map[string]any{"sessionId": "speed-" + id, "status": "idle", "messagingSocketPath": socket, "kind": "interactive", "cwd": root})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "claude", "sessions", strconv.Itoa(os.Getpid())+".json"), session, 0o600); err != nil {
		return err
	}
	var server *exec.Cmd
	var serverIn io.Closer
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		verb, rest, _ := strings.Cut(in.Text(), " ")
		var r reply
		var err error
		switch verb {
		case "hook":
			cmd := exec.Command(bin, "hook", "claude")
			cmd.Stdin = strings.NewReader(rest)
			r.Wall, r.CPU, err = timed(cmd, os.Environ())
		case "whoami":
			r.Wall, r.CPU, err = timed(exec.Command(bin, "whoami"), os.Environ())
		case "mcp":
			server = exec.Command(bin, "mcp", "--engine", "claude")
			if serverIn, err = server.StdinPipe(); err == nil {
				err = server.Start()
			}
			if err == nil {
				r.MCP = server.Process.Pid
			}
		}
		if err != nil {
			r.Error = err.Error()
		}
		lines <- r
	}
	if server != nil {
		serverIn.Close()
		return server.Wait()
	}
	return nil
}
