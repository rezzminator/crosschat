package link

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// fakeSSH installs a fake ssh through CROSSCHAT_SSH: every call's argv goes to dir/log, one line, each
// argument closed by "|"; the answer comes from dir/{host}.out, .err, .exit and .sleep.
func fakeSSH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
line=$(printf '%s|' "$@"); echo "$line" >> "$FAKE_DIR/log"
host=
while [ $# -gt 0 ]; do if [ "$1" = -- ]; then host=$2; break; fi; shift; done
[ -f "$FAKE_DIR/$host.sleep" ] && sleep 30
[ -f "$FAKE_DIR/$host.err" ] && cat "$FAKE_DIR/$host.err" >&2
[ -f "$FAKE_DIR/$host.out" ] && cat "$FAKE_DIR/$host.out"
exit $(cat "$FAKE_DIR/$host.exit" 2>/dev/null || echo 0)
`
	bin := filepath.Join(dir, "ssh")
	if err := testjail.WriteExecutable(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSCHAT_SSH", bin)
	t.Setenv("FAKE_DIR", dir)
	return dir
}

func answer(t *testing.T, dir, host, kind, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, host+"."+kind), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readLog(t *testing.T, dir string) []string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, "log"))
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

const remotePrefix = `-o|BatchMode=yes|-o|ConnectTimeout=10|--|devbox|PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH" `

func TestArgvQuotesEveryWordAndAsksATtyOnlyWhenTold(t *testing.T) {
	for _, row := range []struct {
		name  string
		link  Link
		tty   bool
		words []string
		want  string
	}{
		{"plain", Link{Host: "devbox"}, false, []string{"status", "alpha"}, remotePrefix + `'crosschat' 'status' 'alpha'|`},
		{"own binary", Link{Host: "devbox", Bin: "/opt/cc/crosschat"}, false, []string{"last", "a"}, remotePrefix + `'/opt/cc/crosschat' 'last' 'a'|`},
		{"tty", Link{Host: "devbox"}, true, []string{"open", "alpha"}, `-t|` + remotePrefix + `'crosschat' 'open' 'alpha'|`},
		{"quote in a word", Link{Host: "devbox"}, false, []string{"call", "a", "it's $HOME"}, remotePrefix + `'crosschat' 'call' 'a' 'it'\''s $HOME'|`},
	} {
		got := strings.Join(Argv(row.link, row.tty, row.words), "|") + "|"
		if got != row.want {
			t.Errorf("%s:\n got %s\nwant %s", row.name, got, row.want)
		}
	}
}

func TestParseSplitsOnlyAConfiguredLink(t *testing.T) {
	cfg := Config{Self: "mac", Links: map[string]Link{"devbox": {Host: "devbox"}}}
	for _, row := range []struct {
		target string
		want   Address
		err    string
	}{
		{"devbox:builder", Address{"devbox", "builder"}, ""},
		{"devbox:name#ab12", Address{"devbox", "name#ab12"}, ""},
		{"builder", Address{"", "builder"}, ""},
		{"other:builder", Address{"", "other:builder"}, ""},
		{"fix: tests", Address{"", "fix: tests"}, ""},
		{"devbox: tests", Address{"", "devbox: tests"}, ""},
		{"mac:builder", Address{"", "builder"}, ""},
		{"mac:", Address{"", "mac:"}, ""},
		{"/tmp/x:y", Address{"", "/tmp/x:y"}, ""},
		{"devbox:", Address{"", "devbox:"}, "devbox:: no chat after the link name"},
	} {
		got, err := cfg.Parse(row.target)
		if got != row.want || (err == nil) != (row.err == "") || (err != nil && err.Error() != row.err) {
			t.Errorf("Parse(%q) = %+v, %v; want %+v, %q", row.target, got, err, row.want, row.err)
		}
	}
}

func TestConfigRoundTripKeepsUnknownKeysAndMode(t *testing.T) {
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	in := `{"self":"mac","theme":{"a":1},"links":{"devbox":{"host":"devbox","bin":"","note":"mine"}}}`
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.With("lab", Link{Host: "lab.example", Bin: "/x/crosschat"}).Save(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	const want = `{
  "links": {
    "devbox": {
      "bin": "",
      "host": "devbox",
      "note": "mine"
    },
    "lab": {
      "bin": "/x/crosschat",
      "host": "lab.example"
    }
  },
  "self": "mac",
  "theme": {
    "a": 1
  }
}
`
	info, _ := os.Stat(path)
	if string(raw) != want || info.Mode().Perm() != 0o600 {
		t.Errorf("links file mode %v:\n%s\nwant 0600:\n%s", info.Mode().Perm(), raw, want)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "parse "+path) {
		t.Errorf("Load of a malformed file = %v; want a parse error naming %s", err, path)
	}
}

func TestRunPassesTheRemoteExitAndNamesAnUnreachableLink(t *testing.T) {
	dir := fakeSSH(t)
	l := Link{Host: "devbox"}
	answer(t, dir, "devbox", "out", "remote out\n")
	answer(t, dir, "devbox", "err", "remote warn\n")
	answer(t, dir, "devbox", "exit", "4")
	var out, errOut bytes.Buffer
	code, err := Run(context.Background(), "devbox", l, false, []string{"status", "x"}, nil, &out, &errOut)
	if code != 4 || err != nil || out.String() != "remote out\n" || errOut.String() != "remote warn\n" {
		t.Errorf("remote exit 4 = %d, %v, %q, %q", code, err, out.String(), errOut.String())
	}
	answer(t, dir, "devbox", "exit", "255")
	answer(t, dir, "devbox", "err", "ssh: Could not resolve hostname devbox\n")
	out.Reset()
	errOut.Reset()
	code, err = Run(context.Background(), "devbox", l, false, []string{"status", "x"}, nil, &out, &errOut)
	if code != 1 || err == nil || err.Error() != "link devbox unreachable: ssh: Could not resolve hostname devbox" || errOut.String() != "" {
		t.Errorf("ssh failure = %d, %v, stderr %q", code, err, errOut.String())
	}
	// With a tty ssh's stderr is shown as it comes, and still names the failure.
	errOut.Reset()
	code, err = Run(context.Background(), "devbox", l, true, []string{"open", "x"}, nil, &out, &errOut)
	if code != 1 || err == nil || err.Error() != "link devbox unreachable: ssh: Could not resolve hostname devbox" || errOut.String() != "ssh: Could not resolve hostname devbox\n" {
		t.Errorf("ssh failure with a tty = %d, %v, stderr %q", code, err, errOut.String())
	}
	if got := readLog(t, dir)[0]; got != remotePrefix+`'crosschat' 'status' 'x'|` {
		t.Errorf("argv = %s", got)
	}
}

func TestGatherListsEveryLinkWithoutFanOutAndNamesTheFailed(t *testing.T) {
	dir := fakeSSH(t)
	listTimeout = 10 * time.Second // the answering links must make it on a loaded host; only the slow one (30s) may miss
	t.Cleanup(func() { listTimeout = ListTimeout })
	if ListTimeout != 5*time.Second {
		t.Fatalf("ListTimeout = %v; want 5s", ListTimeout)
	}
	answer(t, dir, "devbox", "out", `{"chats":[{"address":"builder","engine":"codex"}]}`)
	answer(t, dir, "down", "exit", "255")
	answer(t, dir, "down", "err", "ssh: connect to host down port 22: Connection refused\n")
	answer(t, dir, "slow", "sleep", "")
	answer(t, dir, "broken", "out", "not json")
	cfg := Config{Links: map[string]Link{"devbox": {Host: "devbox"}, "down": {Host: "down"}, "slow": {Host: "slow"}, "broken": {Host: "broken"}}}
	got := cfg.Gather(context.Background(), []string{"--all"})
	var rows []string
	for _, l := range got {
		rows = append(rows, l.Link+"/"+map[bool]string{true: "ok", false: "err"}[l.Err == nil]+"/"+errText(l.Err)+"/"+strings.Repeat("c", len(l.Chats)))
	}
	want := []string{
		"broken/err/broken ls answered no listing: invalid character 'o' in literal null (expecting 'u')/",
		"devbox/ok//c",
		"down/err/link down unreachable: ssh: connect to host down port 22: Connection refused/",
		"slow/err/link slow unreachable: no answer before the deadline/",
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("gathered:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if len(got) != 4 || len(got[1].Chats) != 1 || got[1].Chats[0]["address"] != "builder" {
		t.Fatalf("gathered = %+v; want devbox's one chat second", got)
	}
	for _, line := range readLog(t, dir) {
		if !strings.Contains(line, `'ls' '--json' '--no-links' '--all'|`) {
			t.Errorf("remote ls argv %s; want ls --json --no-links --all", line)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestReplyAddressIsPlainWithoutALinkOfThatName(t *testing.T) {
	cfg := Config{Links: map[string]Link{"mac": {Host: "mac"}}}
	for in, want := range map[string]string{"mac:alpha": "mac:alpha", "lab:alpha": "alpha", "alpha": "alpha"} {
		if got := cfg.ReplyAddress(in); got != want {
			t.Errorf("ReplyAddress(%q) = %q; want %q", in, got, want)
		}
	}
}
