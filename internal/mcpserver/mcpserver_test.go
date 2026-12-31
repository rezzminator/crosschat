package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
	"github.com/rezzminator/crosschat/internal/tools"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// fakeEngine names the chat whose session id the call's _meta carries.
type fakeEngine struct{ woken chan string }

func (fakeEngine) Name() string { return "codex" }
func (fakeEngine) Host([]proc.Process, string) (proc.Process, error) {
	return proc.Process{}, nil
}
func (fakeEngine) Refresh(context.Context, registry.Chat) (registry.Event, error) {
	return registry.Event{}, nil
}
func (f fakeEngine) Wake(_ context.Context, c registry.Chat, text string) error {
	f.woken <- c.SessionID + ": " + text
	return nil
}
func (fakeEngine) Caller(ctx context.Context, reg *registry.Registry, _ proc.Process, meta map[string]any, _ map[string]any) (*registry.Chat, error) {
	id, _ := meta["threadId"].(string)
	c, found, err := reg.BySession(ctx, "codex", id)
	if err != nil || !found {
		return nil, errors.Join(err, errors.New("no thread "+id))
	}
	return &c, nil
}

func connect(t *testing.T, reg *registry.Registry, eng engine.Engine, host *proc.Process, hostErr error) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	serverT, clientT := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, reg, eng, host, hostErr, "9.9.9", serverT, Verbs{}) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs.Close()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve = %v; want nil once the client leaves", err)
		}
	})
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, meta mcp.Meta) (string, bool, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Meta: meta, Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	structured, _ := json.Marshal(res.StructuredContent)
	return res.Content[0].(*mcp.TextContent).Text, res.IsError, string(structured)
}

func TestServeRunsEveryToolForTheCallingChatAndWakesItsHost(t *testing.T) {
	ctx := context.Background()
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
	for _, sid := range []string{"t-one", "t-two"} {
		if _, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: sid, Name: sid, NameSource: "user", HostPID: host.PID, HostStart: host.Start}); err != nil {
			t.Fatal(err)
		}
	}
	eng := fakeEngine{woken: make(chan string, 4)}
	cs := connect(t, reg, eng, &host, nil)

	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	var want []string
	for _, s := range tools.Listed() {
		want = append(want, s.Name)
	}
	slices.Sort(names)
	slices.Sort(want)
	if len(want) == 0 || len(names) != len(want) {
		t.Fatalf("listed tools %v; want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("listed tools %v; want %v", names, want)
		}
	}

	text, isErr, _ := callTool(t, cs, "chats", nil, mcp.Meta{"threadId": "t-two"})
	if rows := strings.Split(text, "\n"); isErr || len(rows) != 2 || !strings.HasPrefix(rows[1], "t-two ") || !strings.HasSuffix(rows[1], "  (this chat)") {
		t.Fatalf("chats = %q (error %v); want t-two's row marked", text, isErr)
	}
	text, isErr, _ = callTool(t, cs, "end_chat", nil, mcp.Meta{"threadId": "t-nine"})
	if !isErr || text != "the calling chat is unknown: no thread t-nine" {
		t.Fatalf("end_chat of an unknown thread = %q (error %v)", text, isErr)
	}
	text, isErr, _ = callTool(t, cs, "message", map[string]any{"to": "t-two", "text": "ping"}, mcp.Meta{"threadId": "t-one"})
	if isErr || text != `delivered to "t-two"` {
		t.Fatalf("message = %q (error %v); want it delivered", text, isErr)
	}
	if got := <-eng.woken; got != "t-two: ping\n\n— crosschat message from \"t-one\" (codex, unknown folder). To answer, use crosschat's message tool with to \"t-one\"." {
		t.Fatalf("woken with %q", got)
	}
	text, isErr, _ = callTool(t, cs, "chats", map[string]any{"chat": "self"}, mcp.Meta{"threadId": "t-two"})
	if isErr || !strings.HasPrefix(text, "t-two · ") {
		t.Fatalf("chats of self = %q (error %v); want t-two, the calling thread", text, isErr)
	}
	text, isErr, _ = callTool(t, cs, "chats", map[string]any{"chat": "nobody"}, nil)
	if !isErr || text != `no chat matches "nobody"` {
		t.Fatalf("chats of nobody = %q (error %v)", text, isErr)
	}
}

func TestServeWithoutAHostStillServesToolsThatNeedNoCaller(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	cs := connect(t, reg, fakeEngine{}, nil, errors.New("no codex ancestor"))
	if text, isErr, _ := callTool(t, cs, "chats", nil, nil); isErr || text != "no chats" {
		t.Fatalf("chats = %q (error %v); want no chats", text, isErr)
	}
	if text, isErr, _ := callTool(t, cs, "end_chat", nil, nil); !isErr || text != "the calling chat is unknown: no codex ancestor" {
		t.Fatalf("end_chat = %q (error %v)", text, isErr)
	}
}

func TestVerbToolsReachOnlyAClientThatDeclaresTheCapability(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	var ran [][]string
	verbs := Verbs{
		List: []Verb{
			{Name: "status", Usage: "CHAT [--json]", Flags: map[string]bool{"json": false}},
			{Name: "reload", Usage: "[--chat CHAT] [--then PROMPT] [--force]", Flags: map[string]bool{"chat": true, "then": true, "force": false}, Repeatable: map[string]bool{"then": true}},
		},
		Run: func(_ context.Context, argv []string) (int, string, any) {
			ran = append(ran, argv)
			return 4, "crosschat: no chat matches \"x\"", map[string]any{"chat_id": "c1"}
		},
	}
	names := func(cs *mcp.ClientSession) string {
		listed, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tool := range listed.Tools {
			out = append(out, tool.Name)
		}
		return strings.Join(out, " ")
	}
	open := func(caps *mcp.ClientCapabilities) *mcp.ClientSession {
		cctx, cancel := context.WithCancel(ctx)
		serverT, clientT := mcp.NewInMemoryTransports()
		done := make(chan error, 1)
		go func() { done <- Serve(cctx, reg, nil, nil, errors.New("no engine"), "9.9.9", serverT, verbs) }()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, &mcp.ClientOptions{Capabilities: caps}).Connect(cctx, clientT, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close(); cancel(); <-done })
		return cs
	}

	plain := open(nil)
	modelOnly := "chats message new_chat end_chat"
	if got := names(plain); got != modelOnly {
		t.Errorf("tools without %s = %s; want %s", VerbsCapability, got, modelOnly)
	}
	if text, isErr, _ := callTool(t, plain, "reload", map[string]any{"force": true}, nil); !isErr || text != `unknown tool "reload": it is served to clients that declare crosschat/verbs` {
		t.Errorf("reload without the capability = %q (error %v)", text, isErr)
	}
	if text, isErr, _ := callTool(t, plain, "chats", map[string]any{"chat": "nobody"}, nil); !isErr || text != `no chat matches "nobody"` {
		t.Errorf("chats without the capability = %q (error %v); want the model tool", text, isErr)
	}
	if len(ran) != 0 {
		t.Errorf("verbs run without the capability: %v", ran)
	}

	capable := open(&mcp.ClientCapabilities{Experimental: map[string]any{VerbsCapability: map[string]any{}}})
	if got, want := names(capable), "status reload"; got != want {
		t.Errorf("tools with %s = %s; want %s", VerbsCapability, got, want)
	}
	for _, tc := range []struct {
		tool       string
		args       map[string]any
		argv, text string
		structured string
	}{
		{"reload", map[string]any{"chat": "x", "then": []string{"a", "b"}, "force": true, "args": []string{"--", "--verbose"}}, "reload --chat x --force --then a --then b -- --verbose", "crosschat: no chat matches \"x\"", `{"exit":4,"result":{"chat_id":"c1"}}`},
		{"status", map[string]any{"args": []string{"x"}, "json": false}, "status x", "crosschat: no chat matches \"x\"", `{"exit":4,"result":{"chat_id":"c1"}}`},
		{"status", map[string]any{"chat": "x"}, "", `status: unknown argument "chat"`, `{"exit":2}`},
		{"reload", map[string]any{"then": "one"}, "", "reload: then: want a list of strings", `{"exit":2}`},
	} {
		ran = nil
		text, isErr, structured := callTool(t, capable, tc.tool, tc.args, nil)
		argv := ""
		if len(ran) == 1 {
			argv = strings.Join(ran[0], " ")
		}
		if !isErr || text != tc.text || structured != tc.structured || argv != tc.argv {
			t.Errorf("%s %v = %q (error %v) %s, ran %q; want %q %s, ran %q", tc.tool, tc.args, text, isErr, structured, argv, tc.text, tc.structured, tc.argv)
		}
	}
}

// subAgents is an engine that starts a child for a sub-agent too.
type subAgents struct {
	fakeEngine
	serves bool
}

func (s subAgents) ListsForSubAgent(context.Context, *registry.Registry, proc.Process, time.Time) (bool, error) {
	return s.serves, nil
}
func (subAgents) FromSubAgent(meta map[string]any) bool { return meta["sub"] == true }

func TestASubAgentIsListedNoToolAndRefusedEveryCall(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, serves := range []bool{true, false} {
		cs := connect(t, reg, subAgents{fakeEngine{}, serves}, &proc.Process{PID: os.Getpid(), Start: start}, nil)
		listed, err := cs.ListTools(ctx, nil)
		if err != nil || (len(listed.Tools) == 0) != serves {
			t.Errorf("a child that serves a sub-agent (%v) lists %d tools, %v", serves, len(listed.Tools), err)
		}
		if got, _ := json.Marshal(cs.InitializeResult().Capabilities.Experimental); string(got) != `{"codex/tool-catalog-cache":{"cacheable":false}}` {
			t.Errorf("experimental capabilities = %s", got)
		}
		for _, spec := range tools.Listed() {
			if text, isErr, _ := callTool(t, cs, spec.Name, nil, mcp.Meta{"sub": true}); !isErr || text != errSubAgent.Error() {
				t.Errorf("%s called by a sub-agent = %q (error %v)", spec.Name, text, isErr)
			}
		}
	}
}

// A server whose client leaves while a message goes into the chat ends only
// once that message is marked: its process may exit right after.
func TestServeEndsAfterTheDeliveryOnItsWay(t *testing.T) {
	ctx := context.Background()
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
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s", HostPID: host.PID, HostStart: host.Start})
	if err != nil {
		t.Fatal(err)
	}
	id, err := reg.Send(ctx, chat, nil, "tester", "hello", false)
	if err != nil {
		t.Fatal(err)
	}
	eng := fakeEngine{woken: make(chan string)} // Wake is held until it is read
	serverT, clientT := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, reg, eng, &host, nil, "9.9.9", serverT, Verbs{}) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		m, err := reg.Message(ctx, id)
		if err == nil && m.ClaimedAt != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("message not claimed within 10s: %+v, %v", m, err)
		}
	}
	cs.Close()
	go func() {
		time.Sleep(100 * time.Millisecond) // the time an early return would have
		<-eng.woken
	}()
	if err := <-done; err != nil {
		t.Fatalf("Serve = %v; want nil once the client leaves", err)
	}
	if m, err := reg.Message(ctx, id); err != nil || m.DeliveredAt == 0 {
		t.Fatalf("message as Serve returned = %+v, %v; want delivered", m, err)
	}
}
