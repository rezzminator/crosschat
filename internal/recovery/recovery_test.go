package recovery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

const rollout = "rollout-2026-01-02T03-04-05-bbbbbbbb-1111-2222-3333-444444444444.jsonl"

func TestRunRebuildsBundle(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", rollout))
	if err != nil {
		t.Fatal(err)
	}
	const thread = "bbbbbbbb-1111-2222-3333-444444444444"
	for _, byPath := range []bool{false, true} {
		home := t.TempDir()
		dir := filepath.Join(home, "sessions", "2026", "01", "02")
		os.MkdirAll(dir, 0o755)
		path := filepath.Join(dir, rollout)
		os.WriteFile(path, raw, 0o644)
		target := thread
		if byPath {
			target = path
		}
		res, err := Run(context.Background(), home, target)
		if err != nil {
			t.Fatalf("Run(%s): %v", target, err)
		}
		want := Result{ThreadID: thread, Rollout: path, Dir: filepath.Join(home, "recovered-"+thread), Messages: 2, Carried: 1, Malformed: 1}
		if res != want {
			t.Errorf("Run(%s) = %+v; want %+v", target, res, want)
		}
		transcript, _ := os.ReadFile(filepath.Join(res.Dir, "transcript.md"))
		wantTranscript := "# Recovered conversation — thread " + thread + "\n\n2 user/assistant messages, parsed from " + path + "\n\n" +
			"## user · 2026-01-02T03:04:08Z\n\nPlease sketch the harbour lighthouse plan\n\n" +
			"## assistant · 2026-01-02T03:04:12Z\n\nThe lighthouse plan is drafted\n\n"
		if string(transcript) != wantTranscript {
			t.Errorf("transcript.md\n got %q\nwant %q", transcript, wantTranscript)
		}
		memory, _ := os.ReadFile(filepath.Join(res.Dir, "compaction-memory.md"))
		wantMemory := "# What survived compaction — thread " + thread + "\n\n1 messages carried through this thread's compactions.\n\n## user · 2026-01-02T03:04:13Z\n\nCarried harbour note\n\n"
		if string(memory) != wantMemory {
			t.Errorf("compaction-memory.md\n got %q\nwant %q", memory, wantMemory)
		}
		brief, _ := os.ReadFile(filepath.Join(res.Dir, "brief.md"))
		if !strings.HasPrefix(string(brief), "# Recovery brief — thread "+thread+"\n") || !strings.Contains(string(brief), "Run `crosschat recover "+thread+"`") || !strings.Contains(string(brief), "### assistant · 2026-01-02T03:04:12Z\n\nThe lighthouse plan is drafted\n") {
			t.Errorf("brief.md lacks its heading, re-run line or last exchange:\n%s", brief)
		}
	}
}

func TestRunRefuses(t *testing.T) {
	home := t.TempDir()
	day := filepath.Join(home, "sessions", "2026", "01", "02")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, thread := range []string{"aaaa1111-1111-2222-3333-444444444444", "aaaa2222-1111-2222-3333-444444444444"} {
		if err := os.WriteFile(filepath.Join(day, "rollout-2026-01-02T10-00-00-"+thread+".jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sessions := filepath.Join(home, "sessions")
	for _, c := range []struct{ target, want string }{
		{"  ", "a thread id or rollout path is required"},
		{"cccccccc-1111-2222-3333-444444444444", "cccccccc-1111-2222-3333-444444444444"},
		{"aaaa", `thread "aaaa" is ambiguous under ` + sessions + ": aaaa1111-1111-2222-3333-444444444444, aaaa2222-1111-2222-3333-444444444444"},
	} {
		if _, err := Run(context.Background(), home, c.target); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Run(%q) error %v; want it to mention %q", c.target, err, c.want)
		}
	}
}
