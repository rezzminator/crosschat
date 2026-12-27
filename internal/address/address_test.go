package address

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestResolveAndOfRoundTrip(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	chats := map[string]registry.Chat{}
	for _, e := range []registry.Event{
		{Kind: registry.Start, Engine: "claude", SessionID: "solo-1", Name: "solo", NameSource: "user"},
		{Kind: registry.Start, Engine: "claude", SessionID: "twin-a", Name: "twin", NameSource: "user"},
		{Kind: registry.Start, Engine: "codex", SessionID: "twin-b", Name: "Twin", NameSource: "engine"},
		{Kind: registry.Start, Engine: "opencode", SessionID: "live", Name: "reborn", NameSource: "auto"},
		{Kind: registry.Start, Engine: "opencode", SessionID: "dead", Name: "reborn", NameSource: "auto"},
		{Kind: registry.End, Engine: "opencode", SessionID: "dead", Source: "exit"},
		{Kind: registry.Start, Engine: "codex", SessionID: "gone", Name: "gone", NameSource: "engine"},
		{Kind: registry.End, Engine: "codex", SessionID: "gone", Source: "exit"},
		{Kind: registry.Start, Engine: "claude", SessionID: "nameless", Directory: "/work/demo"},
		{Kind: registry.Start, Engine: "codex", SessionID: "shadow", Name: "solo-1", NameSource: "user"},
	} {
		c, err := reg.Record(ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		chats[e.SessionID] = c
	}
	// An ended chat that was named what ls shows for a running unnamed one.
	shown := chats["nameless"].DisplayName()
	for _, e := range []registry.Event{
		{Kind: registry.Start, Engine: "claude", SessionID: "was-shown", Name: shown, NameSource: "user"},
		{Kind: registry.End, Engine: "claude", SessionID: "was-shown", Source: "exit"},
	} {
		c, err := reg.Record(ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		chats[e.SessionID] = c
	}
	if c, err := Resolve(ctx, reg, shown); err != nil || c.ChatID != chats["nameless"].ChatID {
		t.Errorf("Resolve(%q) = %s, %v; want the running chat ls shows by it, %s", shown, c.ChatID, err, chats["nameless"].ChatID)
	}
	ended := chats["was-shown"]
	if addr, err := Of(ctx, reg, ended); err != nil || !strings.HasPrefix(addr, shown+"#") {
		t.Errorf("Of(the ended %q) = %q, %v; want %s#hex", shown, addr, err, shown)
	} else if c, err := Resolve(ctx, reg, addr); err != nil || c.ChatID != ended.ChatID {
		t.Errorf("Resolve(%q) = %s, %v; want the ended chat %s", addr, c.ChatID, err, ended.ChatID)
	}

	solo := chats["solo-1"]

	of := func(session string) string {
		c, _, err := reg.BySession(ctx, chats[session].Engine, session)
		if err != nil {
			t.Fatal(err)
		}
		addr, err := Of(ctx, reg, c)
		if err != nil {
			t.Fatal(err)
		}
		return addr
	}
	for _, row := range []struct {
		name    string
		session string
		want    string // the address Of gives; "" checks only that it round-trips
	}{
		{"a unique running name", "solo-1", "solo"},
		{"a running name another running chat shares", "twin-a", ""},
		{"a running name an ended chat shares", "live", "reborn"},
		{"an ended name a running chat shares", "dead", ""},
		{"an ended name nobody else holds", "gone", "gone"},
		{"no name", "nameless", ""},
		{"a name that is another chat's session id", "shadow", ""},
	} {
		addr := of(row.session)
		if row.want != "" && addr != row.want {
			t.Errorf("%s: Of = %q; want %q", row.name, addr, row.want)
		}
		if row.want == "" {
			if chats[row.session].Name != "" && !strings.HasPrefix(addr, chats[row.session].Name+"#") || len(addr) < 4 {
				t.Errorf("%s: Of = %q; want name#hex or an id prefix", row.name, addr)
			}
			if chats[row.session].Name == "" && (len(addr) < MinIDPrefix || !strings.HasPrefix(chats[row.session].ChatID, addr)) {
				t.Errorf("%s: Of = %q; want an id prefix of at least %d", row.name, addr, MinIDPrefix)
			}
		}
		got, err := Resolve(ctx, reg, addr)
		if err != nil || got.ChatID != chats[row.session].ChatID {
			t.Errorf("%s: Resolve(Of = %q) = %s, %v; want %s", row.name, addr, got.ChatID, err, chats[row.session].ChatID)
		}
	}
	for _, row := range []struct {
		name, text, want string
	}{
		{"a name, any case", "SOLO", solo.ChatID},
		{"a session id", "solo-1", solo.ChatID},
		{"a whole chat id", solo.ChatID, solo.ChatID},
		{"a running name beats an ended one", "reborn", chats["live"].ChatID},
		{"an ended name alone", "gone", chats["gone"].ChatID},
		{"the name shown for an unnamed chat", chats["nameless"].DisplayName(), chats["nameless"].ChatID},
	} {
		got, err := Resolve(ctx, reg, row.text)
		if err != nil || got.ChatID != row.want {
			t.Errorf("%s: Resolve(%q) = %s, %v; want %s", row.name, row.text, got.ChatID, err, row.want)
		}
	}
	// A terminal names the running chat it shows; self and me the calling one,
	// even beside a chat of that name, whose own address stays usable.
	pane := "tmux:/run/tmux.sock:%4"
	host := proc.Process{PID: os.Getpid()}
	if host.Start, err = proc.Start(host.PID); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"solo-1", "gone"} {
		if _, err := reg.Set(ctx, chats[session].ChatID, registry.Patch{Terminal: &pane, Host: &host}); err != nil {
			t.Fatal(err)
		}
	}
	mine, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "called-me", Name: "me", NameSource: "engine"})
	if err != nil {
		t.Fatal(err)
	}
	asks := 0
	as := func(c *registry.Chat, err error) context.Context {
		return WithSelf(ctx, func(context.Context, *registry.Registry) (*registry.Chat, error) { asks++; return c, err })
	}
	addr, err := Of(ctx, reg, mine)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name, text string
		ctx        context.Context
		want, err  string
	}{
		{"a terminal", pane, ctx, solo.ChatID, ""},
		{"another pane of it", pane + "2", ctx, "", `no chat matches "` + pane + `2"`},
		{"self", "self", as(&solo, nil), solo.ChatID, ""},
		{"me", "ME", as(&solo, nil), solo.ChatID, ""},
		{"a chat named me", addr, as(&solo, nil), mine.ChatID, ""},
		{"self, unknown", "self", as(nil, nil), "", `no chat matches "self"`},
		{"self, not told", "self", ctx, "", `no chat matches "self"`},
		{"self, unreadable", "me", as(nil, errors.New("no host")), "", `"me" is the calling chat: no host`},
	} {
		got, err := Resolve(row.ctx, reg, row.text)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if got.ChatID != row.want || msg != row.err {
			t.Errorf("%s: Resolve(%q) = %q, %q; want %q, %q", row.name, row.text, got.ChatID, msg, row.want, row.err)
		}
	}
	if asks != 4 {
		t.Errorf("the calling chat was looked for %d times; want 4: only when an address says so", asks)
	}
	_, err = Resolve(ctx, reg, "twin")
	var amb *ErrAmbiguous
	if !errors.As(err, &amb) || len(amb.Candidates) != 2 {
		t.Fatalf("Resolve(twin) error = %v; want ErrAmbiguous with 2 candidates", err)
	}
	for i, session := range []string{"twin-a", "twin-b"} {
		want := Candidate{Address: of(session), State: "idle", Engine: chats[session].Engine}
		if amb.Candidates[i] != want {
			t.Errorf("candidate %d = %+v; want %+v", i, amb.Candidates[i], want)
		}
	}
	for _, text := range []string{"nobody", "", "solo#zz", solo.ChatID[:7]} {
		_, err := Resolve(ctx, reg, text)
		var nf *ErrNotFound
		if !errors.As(err, &nf) || nf.Address != text {
			t.Errorf("Resolve(%q) error = %v; want ErrNotFound", text, err)
		}
	}
	reg.Close()
	_, err = Resolve(ctx, reg, "solo")
	var nf *ErrNotFound
	if err == nil || errors.As(err, &nf) || errors.As(err, &amb) {
		t.Fatalf("Resolve on a closed registry error = %v; want the registry's own error", err)
	}
}
