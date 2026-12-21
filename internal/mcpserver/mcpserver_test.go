package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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

func connect(t *testing.T, reg *registry.Registry, eng fakeEngine, host *proc.Process, hostErr error) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	serverT, clientT := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, reg, eng, host, hostErr, "9.9.9", serverT) }()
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
	for _, s := range tools.Specs {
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

	text, isErr, _ := callTool(t, cs, "whoami", nil, mcp.Meta{"threadId": "t-one"})
	if isErr || text[:len("address: t-one\n")] != "address: t-one\n" {
		t.Fatalf("whoami = %q (error %v); want t-one's row", text, isErr)
	}
	text, isErr, _ = callTool(t, cs, "whoami", nil, mcp.Meta{"threadId": "t-nine"})
	if !isErr || text != "the calling chat is unknown: no thread t-nine" {
		t.Fatalf("whoami of an unknown thread = %q (error %v)", text, isErr)
	}
	text, isErr, structured := callTool(t, cs, "call", map[string]any{"to": "t-two", "message": "ping"}, mcp.Meta{"threadId": "t-one"})
	if isErr {
		t.Fatalf("call = %q; want it sent", text)
	}
	var d struct {
		To       string `json:"to"`
		Delivery string `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(structured), &d); err != nil || d.To != "t-two" || d.Delivery != "delivered" {
		t.Fatalf("call structured = %s, %v; want delivered to t-two", structured, err)
	}
	if got := <-eng.woken; got != "t-two: ping\n\n— crosschat message from \"t-one\" (codex, unknown folder). To answer, call the crosschat call tool with to \"t-one\"." {
		t.Fatalf("woken with %q", got)
	}
	text, isErr, _ = callTool(t, cs, "status", map[string]any{"chat": "nobody"}, nil)
	if !isErr || text != `no chat matches "nobody"` {
		t.Fatalf("status of nobody = %q (error %v)", text, isErr)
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
	if text, isErr, _ := callTool(t, cs, "ls", nil, nil); isErr || text != "no chats" {
		t.Fatalf("ls = %q (error %v); want no chats", text, isErr)
	}
	if text, isErr, _ := callTool(t, cs, "whoami", nil, nil); !isErr || text != "the calling chat is unknown: no codex ancestor" {
		t.Fatalf("whoami = %q (error %v)", text, isErr)
	}
}
