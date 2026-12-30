package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) {
	deliveryWait, deliveryPoll, answerPoll = 300*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
	joinAfter = 24 * time.Hour // a test process outlives the real limit on a slow machine
	os.Exit(testjail.Run(m))
}

var t0 = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

// fleet is a registry holding three chats: alpha (claude, running on this
// process), beta (codex, running, no host) and gamma (ended).
func fleet(t *testing.T) (*registry.Registry, map[string]registry.Chat) {
	t.Helper()
	ctx := context.Background()
	reg, err := registry.Open(ctx, filepath.Join(t.TempDir(), "crosschat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	start, err := proc.Start(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	chats := map[string]registry.Chat{}
	for i, e := range []registry.Event{
		{Kind: registry.Start, Engine: "claude", SessionID: "s-alpha", Name: "alpha", NameSource: "user", Directory: "/work/one", Model: "m1", HostPID: os.Getpid(), HostStart: start},
		{Kind: registry.Start, Engine: "codex", SessionID: "s-beta", Name: "beta", NameSource: "user", Directory: "/work/two"},
		{Kind: registry.Start, Engine: "opencode", SessionID: "s-gamma", Name: "gamma", NameSource: "user", Directory: "/work/one"},
	} {
		e.At = t0.Add(time.Duration(i) * time.Minute)
		c, err := reg.Record(ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		chats[c.Name] = c
	}
	g, err := reg.Record(ctx, registry.Event{Kind: registry.End, Engine: "opencode", SessionID: "s-gamma", Source: "exit", At: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	chats["gamma"] = g
	return reg, chats
}

func run(t *testing.T, reg *registry.Registry, caller *registry.Chat, tool, args string) (Result, error) {
	t.Helper()
	return Run(context.Background(), reg, caller, tool, json.RawMessage(args))
}

func TestLsListsRunningChatsAndFilters(t *testing.T) {
	reg, chats := fleet(t)
	row := func(n string) lsRow {
		c := chats[n]
		return lsRow{n, c.ChatID, c.SessionID, c.Engine, n, c.State, c.Directory, c.LastActivity(), c.Model, "", "pane", "", "", c.LastPrompt, 0, c.EndReason, false, c.Origin}
	}
	for _, tc := range []struct {
		args string
		want []lsRow
		err  string
	}{
		{`{}`, []lsRow{row("alpha"), row("beta")}, ""},
		{``, []lsRow{row("alpha"), row("beta")}, ""},
		{`{"all":true}`, []lsRow{row("alpha"), row("beta"), row("gamma")}, ""},
		{`{"all":true,"engine":"opencode"}`, []lsRow{row("gamma")}, ""},
		{`{"all":true,"directory":"/work/one/"}`, []lsRow{row("alpha"), row("gamma")}, ""},
		{`{"engine":"opencode"}`, []lsRow{}, ""},
		{`{"killed":true}`, []lsRow{}, ""},
		{`{"engine":"vim"}`, nil, `ls: unknown engine "vim" (want claude, codex, opencode or omp)`},
		{`{"every":true}`, nil, `ls: arguments: json: unknown field "every"`},
	} {
		got, err := run(t, reg, nil, "ls", tc.args)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("ls %s error = %v; want %q", tc.args, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ls %s: %v", tc.args, err)
		}
		gotJSON, _ := json.Marshal(got.Data)
		wantJSON, _ := json.Marshal(map[string]any{"chats": tc.want, "killed_count": 0})
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("ls %s data =\n %s\nwant\n %s", tc.args, gotJSON, wantJSON)
		}
	}
	ended, err := run(t, reg, nil, "ls", `{"engine":"opencode","all":true}`)
	if rows := ended.Data.(map[string]any)["chats"].([]lsRow); err != nil || rows[0].EndReason != "exit" {
		t.Errorf("ls end_reason of an ended chat = %+v, %v; want exit", rows, err)
	}
	got, err := run(t, reg, nil, "ls", `{"all":true}`)
	want := "ADDRESS  ENGINE    STATE  FOLDER  LAST ACTIVITY\n" +
		"alpha    claude    idle   one     2026-12-21 10:00:00\n" +
		"beta     codex     idle   two     2026-12-21 10:01:00\n" +
		"gamma    opencode  ended  one     2026-12-21 11:00:00"
	if err != nil || got.Text != want {
		t.Fatalf("ls --all text =\n%s\n%v\nwant\n%s", got.Text, err, want)
	}
	if got, err := run(t, reg, nil, "ls", `{"engine":"opencode"}`); err != nil || got.Text != "no chats" {
		t.Fatalf("empty ls text = %q, %v; want \"no chats\"", got.Text, err)
	}
}

// A capped listing says how many ended chats it left out; uncapped leaves none out, and the filters are
// applied before the cap.
func TestLsSaysHowManyEndedChatsItLeftOut(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t) // gamma is one ended chat already, the oldest
	ended := 1
	for _, tc := range []struct {
		ended   int
		args    string
		rows    int
		leftOut any
	}{
		{100, `{"all":true}`, 102, nil},
		{101, `{"all":true}`, 102, 1},
		{102, `{"all":true}`, 102, 2},
		{102, `{"all":true,"uncapped":true}`, 104, nil},
		{102, `{"all":true,"engine":"opencode"}`, 1, nil},
	} {
		for ; ended < tc.ended; ended++ {
			id := fmt.Sprintf("s-old-%d", ended)
			for _, kind := range []registry.Kind{registry.Start, registry.End} {
				if _, err := reg.Record(ctx, registry.Event{Kind: kind, Engine: "claude", SessionID: id, Source: "exit", At: t0.Add(2*time.Hour + time.Duration(ended)*time.Second)}); err != nil {
					t.Fatal(err)
				}
			}
		}
		got, err := run(t, reg, nil, "ls", tc.args)
		if err != nil {
			t.Fatal(err)
		}
		data := got.Data.(map[string]any)
		if rows := len(data["chats"].([]lsRow)); rows != tc.rows || data["left_out"] != tc.leftOut {
			t.Errorf("ls %s with %d ended: %d rows, left out %v; want %d, %v", tc.args, tc.ended, rows, data["left_out"], tc.rows, tc.leftOut)
		}
		line := fmt.Sprintf("\n%v older ended chats are left out; --uncapped lists them", tc.leftOut)
		if tc.leftOut != nil && !strings.HasSuffix(got.Text, line) {
			t.Errorf("ls %s text ends %q; want %q", tc.args, got.Text[max(0, len(got.Text)-80):], line)
		}
	}
}

// A chat killed, or ended and then killed, leaves ls and stays reachable;
// unkill lists it again, and so does the chat itself once it runs.
func TestKillHidesTheChatFromLs(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	withFakes(t, nil)
	listed := func(args string) string {
		t.Helper()
		res, err := run(t, reg, nil, "ls", args)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range res.Data.(map[string]any)["chats"].([]lsRow) {
			names = append(names, r.Name)
		}
		return strings.Join(names, " ")
	}
	id := chats["gamma"].ChatID
	for _, step := range []struct{ tool, args, text, all, killed, both string }{
		{"kill", `{"chat":"gamma"}`, `"gamma" (` + id + `) had ended; ls lists it no more, unkill brings it back`, "alpha beta", "gamma", "alpha beta gamma"},
		{"last", `{"chat":"gamma"}`, `"gamma" has no answer recorded yet`, "alpha beta", "gamma", "alpha beta gamma"},
		{"unkill", `{"chat":"gamma"}`, `"gamma" (` + id + `) is listed again; open resumes it`, "alpha beta gamma", "", "alpha beta gamma"},
		{"unkill", `{"chat":"gamma"}`, `"gamma" (` + id + `) had no pending kill`, "alpha beta gamma", "", "alpha beta gamma"},
		{"kill", `{"chat":"` + id + `","now":true}`, `"gamma" (` + id + `) had ended; ls lists it no more, unkill brings it back`, "alpha beta", "gamma", "alpha beta gamma"},
	} {
		res, err := run(t, reg, nil, step.tool, step.args)
		if err != nil || res.Text != step.text {
			t.Errorf("%s %s = %q, %v; want %q", step.tool, step.args, res.Text, err, step.text)
		}
		if all, killed, both := listed(`{"all":true}`), listed(`{"killed":true}`), listed(`{"all":true,"killed":true}`); all != step.all || killed != step.killed || both != step.both {
			t.Errorf("after %s %s: ls --all %q, --killed %q, both %q; want %q, %q, %q", step.tool, step.args, all, killed, both, step.all, step.killed, step.both)
		}
	}
	for _, e := range []struct {
		kind                         registry.Kind
		engine, session, source, all string
	}{
		{registry.Start, "opencode", "s-gamma", "resume", "alpha beta gamma"},
		{registry.End, "opencode", "s-gamma", "exit", "alpha beta gamma"},
		{registry.End, "codex", "s-beta", "killed", "alpha gamma"},
	} {
		if _, err := reg.Record(ctx, registry.Event{Kind: e.kind, Engine: e.engine, SessionID: e.session, Source: e.source}); err != nil {
			t.Fatal(err)
		}
		if all := listed(`{"all":true}`); all != e.all {
			t.Errorf("after %s of %s: ls --all %q; want %q", e.kind, e.session, all, e.all)
		}
	}
}

func TestStatusFacts(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	path := filepath.Join(t.TempDir(), "rollout-2026-01-02T03-04-05-bbbbbbbb-1111-2222-3333-444444444444.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"s-beta","cwd":"/work/two","source":"cli"}}`+"\n"+`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":500},"model_context_window":2000}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ago := func(s int) time.Time { return time.Now().Add(-time.Duration(s) * time.Second) }
	record := func(e registry.Event) {
		t.Helper()
		e.Engine, e.SessionID = "codex", "s-beta"
		if _, err := reg.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	read := func() statusData {
		t.Helper()
		res, err := run(t, reg, nil, "status", `{"chat":"beta"}`)
		if err != nil {
			t.Fatal(err)
		}
		return res.Data.(statusData)
	}
	record(registry.Event{Kind: registry.Prompt, Prompt: "go", TranscriptPath: path, At: ago(90)})
	if d := read(); d.IdleSeconds != 0 || time.Since(time.UnixMilli(d.TurnStartedAt)).Round(10*time.Second) != 90*time.Second || d.ContextTokens != 500 || d.ContextWindow != 2000 || d.ContextPct != 25 {
		t.Errorf("a busy chat = %+v; want no idle time, its turn begun 90 s ago, 500 of 2000 tokens (25%%)", d)
	}
	record(registry.Event{Kind: registry.Stop, Answer: "done " + strings.Repeat("x", 600), At: ago(30)})
	if d := read(); d.IdleSeconds < 30 || d.IdleSeconds > 60 || d.TurnStartedAt != 0 || len(d.LastAnswer) != 500 {
		t.Errorf("an idle chat = %+v; want 30 to 60 s idle, no turn, 500 bytes of its answer", d)
	}
	res, err := run(t, reg, nil, "status", `{"chat":"beta"}`)
	if err != nil || !strings.HasSuffix(res.Text, "\nterminal: -\ncontext: 500 of 2000 tokens (25%)") {
		t.Errorf("status text = %q, %v; want the context line last", res.Text, err)
	}
	// a transcript that cannot be read is said, never shown as an empty context
	if err := os.WriteFile(path, []byte(`{"type":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := read(); d.ContextTokens != 0 || d.ContextError != "read rollout "+path+`: its first line is "other", not session_meta` {
		t.Errorf("an unreadable transcript = %+v; want context_error to say why", d)
	}
}

func TestStatusLastWhoamiAndName(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	alpha := chats["alpha"]
	var err error
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Prompt, Engine: "claude", SessionID: "s-alpha", Prompt: "hi", At: t0.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: "claude", SessionID: "s-alpha", Answer: "hello back", Effort: "high", At: t0.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if alpha, err = reg.Get(ctx, alpha.ChatID); err != nil {
		t.Fatal(err)
	}
	// gamma renamed beta shares the name with the running beta: name#hex,
	// the hex one past the ids' common prefix, at least 4.
	common := 0
	for chats["gamma"].ChatID[common] == chats["beta"].ChatID[common] {
		common++
	}
	gammaHex := chats["gamma"].ChatID[:max(4, common+1)]
	statusText := "address: alpha\nchat id: " + alpha.ChatID + "\nsession id: s-alpha\nengine: claude\nstate: idle\nmodel: m1\neffort: high\ndirectory: /work/one\ntranscript: -\nprompts: 1\nlast prompt: hi\nlast answer: 2026-12-21 10:03:00\nborn: 2026-12-21 10:00:00\nhosting: pane\nterminal: -"
	for _, tc := range []struct {
		tool, args string
		caller     *registry.Chat
		want, err  string
	}{
		{"status", `{"chat":"alpha"}`, nil, statusText, ""},
		{"status", `{"chat":"gamma"}`, nil, "address: gamma\nchat id: " + chats["gamma"].ChatID + "\nsession id: s-gamma\nengine: opencode\nstate: ended\nmodel: -\neffort: -\ndirectory: /work/one\ntranscript: -\nprompts: 0\nlast prompt: -\nlast answer: -\nborn: 2026-12-21 10:02:00\nhosting: pane\nterminal: -\nended: 2026-12-21 11:00:00 (exit)", ""},
		{"status", `{}`, nil, "", "status: chat is required"},
		{"status", `{"chat":"nobody"}`, nil, "", `no chat matches "nobody"`},
		{"whoami", `{}`, &alpha, statusText, ""},
		{"whoami", `{}`, nil, "", "whoami: the caller is not a chat"},
		{"last", `{"chat":"alpha"}`, nil, "last answer of \"alpha\" at 2026-12-21 10:03:00:\n\nhello back", ""},
		{"last", `{"chat":"beta"}`, nil, `"beta" has no answer recorded yet`, ""},
		{"name", `{"name":"delta"}`, &alpha, `named "delta"; address "delta"; the engine's own title is unchanged (only the running process can, and it has no outside route)`, ""},
		{"name", `{"name":"beta","chat":"gamma"}`, nil, `named "beta"; address "beta#` + gammaHex + `"; the engine's own title is unchanged (only a running session on a screen has a route)`, ""},
		{"name", `{"name":"a#b"}`, &alpha, "", `name: "a#b" is not a name (no '#', ':' or line breaks, not empty, not self or me)`},
		{"name", `{"name":" "}`, &alpha, "", `name: " " is not a name (no '#', ':' or line breaks, not empty, not self or me)`},
		{"name", `{"name":"x"}`, nil, "", "name: the caller is not a chat; name one with chat"},
		{"nap", `{}`, nil, "", `unknown tool "nap"`},
	} {
		got, err := run(t, reg, tc.caller, tc.tool, tc.args)
		if got.Text != tc.want || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("%s %s =\n%q, %v\nwant\n%q, %q", tc.tool, tc.args, got.Text, err, tc.want, tc.err)
		}
	}
	if c, err := reg.Get(ctx, alpha.ChatID); err != nil || c.Name != "delta" || c.NameSource != "user" {
		t.Fatalf("alpha after name = %+v, %v; want delta (user)", c, err)
	}
}

func TestCallDeliversQueuesAndWaits(t *testing.T) {
	ctx := context.Background()
	reg, chats := fleet(t)
	alpha := chats["alpha"]

	// A stand-in receiver: takes beta's mail, then answers it.
	receive := func(answer string) {
		go func() {
			for i := 0; i < 200; i++ {
				msgs, err := reg.Claim(ctx, chats["beta"].ChatID, registry.ByWake)
				if err == nil && len(msgs) > 0 {
					for _, m := range msgs {
						reg.Delivered(ctx, m.ID)
					}
					if answer != "" {
						time.Sleep(10 * time.Millisecond) // the answer comes after the delivery's millisecond
						reg.Record(ctx, registry.Event{Kind: registry.Stop, Engine: "codex", SessionID: "s-beta", Answer: answer})
					}
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}
	for _, tc := range []struct {
		name, args string
		caller     *registry.Chat
		receiver   func()
		want       callData
		err        string
	}{
		{"to an ended chat", `{"to":"gamma","message":"later"}`, &alpha, nil,
			callData{To: "gamma", ToState: "ended", Delivery: "queued", Reason: "the receiver is not running; it gets the message when it is resumed"}, ""},
		{"never picked up", `{"to":"beta","message":"one"}`, &alpha, nil,
			callData{To: "beta", ToState: "idle", Delivery: "queued", Reason: "the receiver is running and has not picked it up yet"}, ""},
		{"delivered", `{"to":"beta","message":"two"}`, nil, func() { receive("") },
			callData{To: "beta", ToState: "idle", Delivery: "delivered"}, ""},
		{"answered", `{"to":"beta","message":"three","wait":5}`, &alpha, func() { receive("done") },
			callData{To: "beta", ToState: "idle", Delivery: "delivered", Answered: true, Answer: "done"}, ""},
		{"no answer in time", `{"to":"beta","message":"four","wait":1}`, &alpha, func() { receive("") },
			callData{To: "beta", ToState: "idle", Delivery: "delivered", TimedOut: true}, ""},
		{"itself", `{"to":"alpha","message":"me"}`, &alpha, nil, callData{}, "call: a chat may not call itself"},
		{"wait too long", `{"to":"beta","message":"x","wait":601}`, &alpha, nil, callData{}, "call: wait 601 is outside 0 to 600 seconds"},
		{"empty", `{"to":"beta","message":""}`, &alpha, nil, callData{}, "call: message is empty"},
	} {
		// Earlier rows' undelivered mail would be claimed with this row's.
		for _, c := range chats {
			msgs, _ := reg.Claim(ctx, c.ChatID, registry.ByHook)
			for _, m := range msgs {
				reg.Delivered(ctx, m.ID)
			}
		}
		if tc.receiver != nil {
			tc.receiver()
		}
		got, err := run(t, reg, tc.caller, "call", tc.args)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%s: error = %v; want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		d := got.Data.(callData)
		tc.want.MessageID = d.MessageID
		if !reflect.DeepEqual(d, tc.want) {
			t.Errorf("%s: call = %+v; want %+v", tc.name, d, tc.want)
		}
		m, err := reg.Message(ctx, d.MessageID)
		wantLabel := "alpha"
		if tc.caller == nil {
			wantLabel = "tester"
		}
		if err != nil || m.FromLabel != wantLabel || m.AwaitsAnswer != (tc.want.Answered || tc.want.TimedOut) {
			t.Errorf("%s: stored message = %+v, %v; want from %q", tc.name, m, err, wantLabel)
		}
	}
	got, err := run(t, reg, &alpha, "call", `{"to":"gamma","message":"later"}`)
	want := `message ` + jsonInt(got.Data.(callData).MessageID) + ` to "gamma" (ended): queued: the receiver is not running; it gets the message when it is resumed`
	if err != nil || got.Text != want {
		t.Fatalf("call text = %q, %v; want %q", got.Text, err, want)
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestNeedsCaller(t *testing.T) {
	for _, tc := range []struct {
		tool, args string
		want       bool
	}{
		{"whoami", `{}`, true}, {"call", `{"to":"x"}`, true}, {"name", `{"name":"x"}`, true},
		{"name", `{"name":"x","chat":"y"}`, false}, {"ls", `{}`, false}, {"status", `{"chat":"x"}`, false}, {"last", `{"chat":"x"}`, false},
		{"exit", `{}`, true}, {"kill", `{"chat":"x"}`, false},
		{"branch", `{}`, true}, {"branch", `{"chat":"x"}`, false}, {"reload", `{"model":"m"}`, true}, {"reload", `{"chat":"x"}`, false},
		{"space", `{"name":"s"}`, true}, {"space", `{"chat":"x"}`, false},
	} {
		if got := NeedsCaller(tc.tool, json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("NeedsCaller(%s, %s) = %v; want %v", tc.tool, tc.args, got, tc.want)
		}
	}
	for _, s := range Specs {
		var schema map[string]any
		if err := json.Unmarshal(s.InputSchema, &schema); err != nil || schema["type"] != "object" {
			t.Errorf("spec %s schema = %s, %v; want a JSON object schema", s.Name, s.InputSchema, err)
		}
		if tools[s.Name] == nil {
			t.Errorf("spec %s has no implementation", s.Name)
		}
	}
	for _, s := range Specs {
		if s.Name == "open" && !strings.Contains(string(s.InputSchema), `"terminal":{"type":"string","enum":["auto","tmux","herdr"]`) {
			t.Errorf("open's schema = %s; want terminal auto|tmux|herdr", s.InputSchema)
		}
	}
	// The model tools are fifteen (spec section 19); the rest are verbs.
	var names []string
	for _, s := range Specs {
		names = append(names, s.Name)
	}
	if want := "ls status last call whoami name resolve capture keys new open kill exit unkill save"; strings.Join(names, " ") != want {
		t.Errorf("Specs = %s; want %s", strings.Join(names, " "), want)
	}
	cliOnly := []string{}
	for n := range tools {
		if !slices.Contains(names, n) {
			cliOnly = append(cliOnly, n)
		}
	}
	slices.Sort(cliOnly)
	if got, want := strings.Join(cliOnly, " "), "ask branch end join reload schedule space switch"; got != want {
		t.Errorf("command-line-only tools = %s; want %s", got, want)
	}
}

func TestLastNamesEngineAndState(t *testing.T) {
	reg, chats := fleet(t)
	for _, name := range []string{"beta", "gamma"} {
		res, err := run(t, reg, nil, "last", `{"chat":"`+name+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		engine, state := map[string]string{"beta": "codex", "gamma": "opencode"}[name], map[string]string{"beta": "idle", "gamma": "ended"}[name]
		want := map[string]any{"address": name, "answer": "", "answered_at": chats[name].LastAnswerAt, "engine": engine, "state": state}
		if got := fmt.Sprint(res.Data); got != fmt.Sprint(want) {
			t.Errorf("last %s data = %s; want %v", name, got, want)
		}
	}
}

// What capture's tail argument gets is said as the terminal backends do it.
func TestCaptureSaysWhatTailGets(t *testing.T) {
	for _, s := range Specs {
		if s.Name != "capture" {
			continue
		}
		var schema struct {
			Properties map[string]struct{ Description string } `json:"properties"`
		}
		want := "Only the last this many lines of the screen and its scrollback; 0 (the default) everything the terminal still holds, scrollback included."
		if err := json.Unmarshal(s.InputSchema, &schema); err != nil || schema.Properties["tail"].Description != want {
			t.Errorf("capture tail = %q, %v; want %q", schema.Properties["tail"].Description, err, want)
		}
		return
	}
	t.Error("no capture tool in Specs")
}
