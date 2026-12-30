package capture

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func TestOmpLineMapsEachExtensionLine(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "/cfg/agent")
	const sid = "01a20000-0000-7000-8000-000000000001"
	host := proc.Process{PID: 777, Start: "t0"}
	base := registry.Event{Engine: "omp", SessionID: sid, Home: "/cfg/agent", HostPID: 777, HostStart: "t0"}
	with := func(f func(*registry.Event)) registry.Event { e := base; f(&e); return e }
	for _, row := range []struct {
		name, fields string
		want         registry.Event
	}{
		{"start", `"op":"start","source":"startup","file":"/s/a.jsonl","directory":"/work/pier","chat":"c-1"`, with(func(e *registry.Event) {
			e.Kind, e.Source, e.TranscriptPath, e.Directory, e.ChatID = registry.Start, "startup", "/s/a.jsonl", "/work/pier", "c-1"
		})},
		{"start titled by omp", `"op":"start","source":"resume","title":"Pier"`, with(func(e *registry.Event) {
			e.Kind, e.Source, e.Name, e.NameSource = registry.Start, "resume", "Pier", "engine"
		})},
		{"prompt", `"op":"prompt","text":"hi","model":"p/m","effort":"auto","chat":"c-1"`, with(func(e *registry.Event) {
			e.Kind, e.Prompt, e.Model, e.Effort, e.ChatID = registry.Prompt, "hi", "p/m", "auto", "c-1"
		})},
		{"busy", `"op":"busy"`, with(func(e *registry.Event) { e.Kind, e.State = registry.Refresh, registry.StateBusy })},
		{"stop", `"op":"stop","answer":"done"`, with(func(e *registry.Event) { e.Kind, e.Answer = registry.Stop, "done" })},
		{"fail", `"op":"fail","error":"overloaded"`, with(func(e *registry.Event) { e.Kind, e.Error = registry.Refresh, "overloaded" })},
		{"fail for no reason", `"op":"fail"`, with(func(e *registry.Event) { e.Kind, e.Error = registry.Refresh, "the turn ended in an error" })},
		{"idle", `"op":"idle"`, with(func(e *registry.Event) { e.Kind, e.State = registry.Refresh, registry.StateIdle })},
		{"title a person gave", `"op":"title","title":"Mine","renamed":true`, with(func(e *registry.Event) { e.Kind, e.Name, e.NameSource = registry.Refresh, "Mine", "user" })},
		{"waiting", `"op":"waiting","for":"permission"`, with(func(e *registry.Event) {
			e.Kind, e.State, e.WaitingFor = registry.Refresh, registry.StateWaiting, "permission"
		})},
		{"answered", `"op":"waiting","for":""`, with(func(e *registry.Event) { e.Kind, e.State = registry.Refresh, registry.StateBusy })},
		{"end", `"op":"end","reason":"exit"`, with(func(e *registry.Event) { e.Kind, e.Source = registry.End, "exit" })},
	} {
		got, record, err := ompLine([]byte(`{"session":"`+sid+`",`+row.fields+`}`), host)
		if err != nil || !record || got != row.want {
			t.Errorf("%s: ompLine =\n %+v, %v, %v\nwant\n %+v", row.name, got, record, err, row.want)
		}
	}
	if _, record, err := ompLine([]byte(`{"op":"ack","id":3,"ok":true}`), host); record || err != nil {
		t.Errorf("an ack: record %v, %v; want neither", record, err)
	}
	for _, row := range []struct{ line, err string }{
		{`{`, "decode omp line: unexpected end of JSON input"},
		{`{"op":"stop"}`, `omp "stop" line has no session`},
		{`{"op":"paint","session":"x"}`, `omp line "paint" is not captured`},
	} {
		if _, record, err := ompLine([]byte(row.line), host); record || err == nil || err.Error() != row.err {
			t.Errorf("%s: ompLine = %v, %v; want error %q", row.line, record, err, row.err)
		}
	}
}

// omp may name a folder through a link (macOS's /tmp); the record holds the folder other engines name.
func TestOmpStartRecordsTheRealFolder(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	e, _, err := ompLine([]byte(`{"op":"start","session":"s1","directory":"`+link+`"}`), proc.Process{PID: 777, Start: "t0"})
	if err != nil || e.Directory != real {
		t.Fatalf("directory = %q, %v; want %q", e.Directory, err, real)
	}
}

// One screen: /new ends the chat it leaves, going back to an earlier prompt goes on as the same one.
func TestLineFollowsAnOmpScreenFromSessionToSession(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := proc.Process{PID: 777, Start: "t0"}
	record := func(lines ...string) {
		t.Helper()
		for _, l := range lines {
			if err := Line(ctx, reg, "omp", host, []byte(l)); err != nil {
				t.Fatalf("Line(%s) = %v", l, err)
			}
		}
	}
	chat := func(session string) registry.Chat {
		t.Helper()
		c, found, err := reg.BySession(ctx, "omp", session)
		if err != nil || !found {
			t.Fatalf("chat of %s = %v, %v", session, found, err)
		}
		return c
	}
	minted, err := reg.Mint(ctx, registry.Chat{Engine: "omp", Name: "pier"})
	if err != nil {
		t.Fatal(err)
	}
	record(`{"op":"start","session":"s1","source":"startup","chat":"`+minted.ChatID+`"}`, `{"op":"busy","session":"s1"}`,
		`{"op":"prompt","session":"s1","text":"paint"}`, `{"op":"stop","session":"s1","answer":"painted"}`, `{"op":"title","session":"s1","title":"omp's own"}`)
	if c := chat("s1"); c.ChatID != minted.ChatID || c.State != registry.StateIdle || c.LastAnswer != "painted" || c.Name != "pier" || c.PromptCount != 1 {
		t.Fatalf("chat = %+v; want the minted one, idle, painted, still named pier", c)
	}
	record(`{"op":"busy","session":"s1"}`, `{"op":"fail","session":"s1","error":"overloaded"}`)
	if c := chat("s1"); c.State != registry.StateIdle || c.LastError != "overloaded" || c.LastAnswer != "painted" {
		t.Fatalf("after a failed turn = %+v; want idle, the error and the last answer", c)
	}
	record(`{"op":"start","session":"s2","source":"clear"}`)
	if c := chat("s2"); c.ChatID != minted.ChatID {
		t.Fatalf("after going back = chat %s; want %s", c.ChatID, minted.ChatID)
	}
	record(`{"op":"start","session":"s3","source":"startup"}`)
	if fresh, left := chat("s3"), chat("s2"); fresh.ChatID == left.ChatID || !fresh.Running() || left.Running() || left.EndReason != "replaced" {
		t.Fatalf("after /new: %+v beside %+v; want a new chat, the old one replaced", fresh, left)
	}
}
