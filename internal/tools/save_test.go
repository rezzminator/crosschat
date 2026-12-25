package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/registry"
)

func TestSaveAppendsHeaderAndTranscript(t *testing.T) {
	ctx := context.Background()
	reg, _ := fleet(t)
	fixture, err := filepath.Abs("../transcript/testdata/claude/projects/-work-demo/aaaaaaaa-1111-2222-3333-444444444444.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := reg.Record(ctx, registry.Event{Kind: registry.Start, Engine: "claude", SessionID: "aaaaaaaa-1111-2222-3333-444444444444", Name: "saver", NameSource: "user", Directory: "/work/demo", TranscriptPath: fixture, At: t0})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "out.md")
	body := "user: Please sketch the harbour lighthouse plan\n\nassistant: Drafting the lighthouse plan now\n\ntool Write: {\"file_path\":\"plan.md\",\"content\":\"a < b\"}\n\nuser: Now add a \"foghorn\" section\n\n"
	header := "# Chat saver\n\n- engine: claude\n- session: aaaaaaaa-1111-2222-3333-444444444444\n- folder: /work/demo\n- saved: "

	for i := 0; i < 2; i++ {
		res, err := run(t, reg, nil, "save", `{"file":"`+file+`","chat":"saver"}`)
		if err != nil || res.Text != "saved 4 entries of saver to "+file {
			t.Fatalf("save %d = %q, %v", i, res.Text, err)
		}
	}
	got, _ := os.ReadFile(file)
	parts := strings.Split(string(got), "# Chat saver")
	if len(parts) != 3 {
		t.Fatalf("file holds %d headers; want 2 appended saves:\n%s", len(parts)-1, got)
	}
	for _, p := range parts[1:] {
		p = "# Chat saver" + p
		i := strings.Index(p, "\n- entries: 4\n\n")
		if !strings.HasPrefix(p, header) || i < 0 || p[i+len("\n- entries: 4\n\n"):] != body {
			t.Errorf("saved block\n%q\nwant header %q then entries 4 then %q", p, header, body)
		}
	}
	// the caller is the chat when none is named
	if _, err := run(t, reg, &chat, "save", `{"file":"`+file+`"}`); err != nil {
		t.Errorf("save by caller: %v", err)
	}
	// a transcript path stands in for a chat
	out := filepath.Join(t.TempDir(), "path.md")
	res, err := run(t, reg, nil, "save", `{"file":"`+out+`","transcript":"`+fixture+`"}`)
	if err != nil || res.Text != "saved 4 entries of "+fixture+" to "+out {
		t.Fatalf("save of a transcript = %q, %v", res.Text, err)
	}
	got, _ = os.ReadFile(out)
	if i := strings.Index(string(got), "\n- entries: 4\n\n"); !strings.HasPrefix(string(got), "# Transcript "+fixture+"\n\n- engine: claude\n- saved: ") || i < 0 || string(got)[i+len("\n- entries: 4\n\n"):] != body {
		t.Errorf("saved transcript = %q", got)
	}
	for _, bad := range []struct{ args, want string }{
		{`{"file":"` + out + `","transcript":"` + fixture + `","chat":"saver"}`, "save: give chat or transcript, not both"},
		{`{"file":"` + out + `","transcript":"/nonexistent/x.jsonl"}`, "save: "},
		{`{"file":""}`, "save: file is required"},
		{`{"file":"` + file + `"}`, "save: chat is required (a shell is not a chat)"},
		{`{"file":"` + file + `","chat":"nobody"}`, `no chat matches "nobody"`},
		{`{"file":"` + t.TempDir() + `/missing/x.md","chat":"saver"}`, "save: open "},
	} {
		if _, err := run(t, reg, nil, "save", bad.args); err == nil || !strings.HasPrefix(err.Error(), bad.want) {
			t.Errorf("save %s: error %v; want prefix %q", bad.args, err, bad.want)
		}
	}
}
