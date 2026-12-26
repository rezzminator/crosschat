package capture

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func TestOpencodeLineMapsEachPluginLine(t *testing.T) {
	t.Setenv("OPENCODE_CONFIG_DIR", "/cfg/opencode")
	const sid = "ses_d675f771affeo06NNe1Y2MB2V1"
	host := proc.Process{PID: 777, Start: "t0"}
	base := registry.Event{Engine: "opencode", SessionID: sid, Home: "/cfg/opencode", HostPID: 777, HostStart: "t0"}
	with := func(f func(*registry.Event)) registry.Event { e := base; f(&e); return e }
	for _, tc := range []struct {
		name, line string
		want       registry.Event
		record     bool
	}{
		{"start", `{"op":"start","session":"` + sid + `","directory":"/work/demo","title":"New session - x"}`, with(func(e *registry.Event) {
			e.Kind, e.Source, e.Directory, e.Name, e.NameSource = registry.Start, "startup", "/work/demo", "New session - x", "auto"
		}), true},
		{"start titled", `{"op":"start","session":"` + sid + `","directory":"/work/demo","title":"Greeting"}`, with(func(e *registry.Event) {
			e.Kind, e.Source, e.Directory, e.Name, e.NameSource = registry.Start, "startup", "/work/demo", "Greeting", "engine"
		}), true},
		{"start untitled", `{"op":"start","session":"` + sid + `","directory":"/work/demo"}`, with(func(e *registry.Event) { e.Kind, e.Source, e.Directory = registry.Start, "startup", "/work/demo" }), true},
		{"prompt", `{"op":"prompt","session":"` + sid + `","text":"say hi","model":"opencode/deepseek-v4.1-flash-free"}`, with(func(e *registry.Event) {
			e.Kind, e.Prompt, e.Model = registry.Prompt, "say hi", "opencode/deepseek-v4.1-flash-free"
		}), true},
		{"stop", `{"op":"stop","session":"` + sid + `","answer":"hi"}`, with(func(e *registry.Event) { e.Kind, e.Answer = registry.Stop, "hi" }), true},
		{"title placeholder", `{"op":"title","session":"` + sid + `","title":"New session - 2026-12-21T12:43:07.365Z"}`, with(func(e *registry.Event) {
			e.Kind, e.Name, e.NameSource = registry.Refresh, "New session - 2026-12-21T12:43:07.365Z", "auto"
		}), true},
		{"title renamed", `{"op":"title","session":"` + sid + `","title":"Mine","renamed":true}`, with(func(e *registry.Event) { e.Kind, e.Name, e.NameSource = registry.Refresh, "Mine", "user" }), true},
		{"title placeholder over a person's", `{"op":"title","session":"` + sid + `","title":"New session - x","renamed":true}`, with(func(e *registry.Event) { e.Kind, e.Name, e.NameSource = registry.Refresh, "New session - x", "auto" }), true},
		{"title named", `{"op":"title","session":"` + sid + `","title":"Greeting"}`, with(func(e *registry.Event) { e.Kind, e.Name, e.NameSource = registry.Refresh, "Greeting", "engine" }), true},
		{"end", `{"op":"end","session":"` + sid + `","reason":"deleted"}`, with(func(e *registry.Event) { e.Kind, e.Source = registry.End, "deleted" }), true},
		{"start bound", `{"op":"start","session":"` + sid + `","directory":"/work/demo","chat":"c-1"}`, with(func(e *registry.Event) {
			e.Kind, e.Source, e.Directory, e.ChatID = registry.Start, "startup", "/work/demo", "c-1"
		}), true},
		{"prompt bound", `{"op":"prompt","session":"` + sid + `","text":"hi","chat":"c-1"}`, with(func(e *registry.Event) { e.Kind, e.Prompt, e.ChatID = registry.Prompt, "hi", "c-1" }), true},
		{"waiting permission", `{"op":"waiting","session":"` + sid + `","for":"permission"}`, with(func(e *registry.Event) {
			e.Kind, e.State, e.WaitingFor = registry.Refresh, registry.StateWaiting, "permission"
		}), true},
		{"waiting answered", `{"op":"waiting","session":"` + sid + `","for":""}`, with(func(e *registry.Event) { e.Kind, e.State = registry.Refresh, registry.StateBusy }), true},
		{"ack", `{"op":"ack","id":3,"ok":true}`, registry.Event{}, false},
	} {
		got, record, err := opencodeLine([]byte(tc.line), host)
		if err != nil || record != tc.record || got != tc.want {
			t.Errorf("%s: opencodeLine =\n %+v, %v, %v\nwant\n %+v, %v", tc.name, got, record, err, tc.want, tc.record)
		}
	}
	for _, tc := range []struct{ name, line, err string }{
		{"malformed", `{`, "decode opencode line: unexpected end of JSON input"},
		{"no session", `{"op":"stop"}`, `opencode "stop" line has no session`},
		{"unknown op", `{"op":"idle","session":"x"}`, `opencode line "idle" is not captured`},
	} {
		_, record, err := opencodeLine([]byte(tc.line), host)
		if record || err == nil || err.Error() != tc.err {
			t.Errorf("%s: opencodeLine = %v, %v; want error %q", tc.name, record, err, tc.err)
		}
	}
}

func TestLineRecordsAnOpencodeSessionThroughTheDoor(t *testing.T) {
	ctx := context.Background()
	const sid = "ses_d675f771affeo06NNe1Y2MB2V1"
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	host := proc.Process{PID: 777, Start: "t0"}
	for _, l := range []string{
		`{"op":"start","session":"` + sid + `","directory":"/work/demo","title":"New session - x"}`,
		`{"op":"prompt","session":"` + sid + `","text":"say hi","model":"opencode/m"}`,
		`{"op":"title","session":"` + sid + `","title":"Greeting"}`,
		`{"op":"stop","session":"` + sid + `","answer":"hi"}`,
	} {
		if err := Line(ctx, reg, "opencode", host, []byte(l)); err != nil {
			t.Fatalf("Line(%s) = %v", l, err)
		}
	}
	c, found, err := reg.BySession(ctx, "opencode", sid)
	if err != nil || !found {
		t.Fatalf("chat of %s = %v, %v", sid, found, err)
	}
	if c.State != registry.StateIdle || c.Name != "Greeting" || c.NameSource != "engine" || c.LastAnswer != "hi" || c.PromptCount != 1 || c.Directory != "/work/demo" || c.HostPID != 777 {
		t.Fatalf("chat = %+v; want idle, Greeting/engine, answer hi, 1 prompt, /work/demo, host 777", c)
	}
	// A session never started here is adopted by its first prompt.
	if err := Line(ctx, reg, "opencode", host, []byte(`{"op":"prompt","session":"ses_other","text":"yo","model":"p/m"}`)); err != nil {
		t.Fatal(err)
	}
	if o, found, err := reg.BySession(ctx, "opencode", "ses_other"); err != nil || !found || o.State != registry.StateBusy {
		t.Fatalf("adopted chat = %+v, %v, %v; want busy", o, found, err)
	}
	for _, tc := range []struct{ line, state, waitingFor string }{
		{`{"op":"waiting","session":"ses_other","for":"question"}`, registry.StateWaiting, "question"},
		{`{"op":"waiting","session":"ses_other","for":""}`, registry.StateBusy, ""},
	} {
		if err := Line(ctx, reg, "opencode", host, []byte(tc.line)); err != nil {
			t.Fatal(err)
		}
		if o, _, _ := reg.BySession(ctx, "opencode", "ses_other"); o.State != tc.state || o.WaitingFor != tc.waitingFor {
			t.Fatalf("after %s chat = %s/%q; want %s/%q", tc.line, o.State, o.WaitingFor, tc.state, tc.waitingFor)
		}
	}
	if err := Line(ctx, reg, "opencode", host, []byte(`{"op":"end","session":"`+sid+`","reason":"deleted"}`)); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := reg.BySession(ctx, "opencode", sid); c.State != registry.StateEnded || c.EndReason != "deleted" {
		t.Fatalf("chat after end = %+v; want ended, deleted", c)
	}
}
