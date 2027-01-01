package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/link"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/testjail"
)

// fakeSSH is CROSSCHAT_SSH: argv to dir/log (one line a call, each argument closed by "|"), the answer
// from dir/{host}.out, .err and .exit.
func fakeSSH(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CROSSCHAT_STATE", t.TempDir())
	dir := t.TempDir()
	script := `#!/bin/sh
line=$(printf '%s|' "$@"); echo "$line" >> "$FAKE_DIR/log"
host=
while [ $# -gt 0 ]; do if [ "$1" = -- ]; then host=$2; break; fi; shift; done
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

func sshLog(dir string) string {
	raw, _ := os.ReadFile(filepath.Join(dir, "log"))
	return string(raw)
}

const sshHead = `-o|BatchMode=yes|-o|ConnectTimeout=10|--|devbox|PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH" `

// linked is a machine named mac with the link devbox.
func linked(t *testing.T) string {
	t.Helper()
	dir := fakeSSH(t)
	for _, args := range [][]string{{"link", "add", "devbox", "--host", "devbox"}, {"link", "self", "mac"}} {
		if code, _, errOut := runCLI(t, "", args...); code != 0 {
			t.Fatalf("%v = %d, %s", args, code, errOut)
		}
	}
	return dir
}

func TestLinkedAddressRunsTheVerbThereWithItsArgumentsAsGiven(t *testing.T) {
	dir := linked(t)
	answer(t, dir, "devbox", "out", "far says hi\n")
	answer(t, dir, "devbox", "err", "far warns\n")
	answer(t, dir, "devbox", "exit", "5")
	for _, row := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "devbox:alpha", "--json"}, `'status' 'alpha' '--json'|`},
		{[]string{"last", "devbox:name#ab12"}, `'last' 'name#ab12'|`},
		{[]string{"call", "devbox:alpha", "hello there", "--wait", "5"}, `'call' 'alpha' 'hello there' '--wait' '5'|`},
		{[]string{"call", "--from", "me", "devbox:alpha", "hi"}, `'call' '--reply-via' 'mac:me' 'alpha' 'hi'|`},
		{[]string{"call", "--from=me", "devbox:alpha", "hi"}, `'call' '--reply-via' 'mac:me' 'alpha' 'hi'|`},
		{[]string{"call", "--from", "me", "devbox:alpha", "--", "--help"}, `'call' '--reply-via' 'mac:me' 'alpha' '--' '--help'|`},
		{[]string{"ask", "--timeout", "9", "devbox:alpha", "q"}, `'ask' '--timeout' '9' 'alpha' 'q'|`},
		{[]string{"ask", "--from", "me", "devbox:alpha", "q"}, `'ask' '--reply-via' 'mac:me' 'alpha' 'q'|`},
		{[]string{"watch", "devbox:alpha", "--once"}, `'watch' 'alpha' '--once'|`},
		{[]string{"schedule", "set", "--in", "5m", "--prompt", "x", "--chat", "devbox:alpha"}, `'schedule' 'set' '--in' '5m' '--prompt' 'x' '--chat' 'alpha'|`},
		{[]string{"kill", "devbox:alpha", "--now"}, `'kill' 'alpha' '--now'|`},
		{[]string{"keys", "--delay", "5", "devbox:alpha", "Enter"}, `'keys' '--delay' '5' 'alpha' 'Enter'|`},
		{[]string{"name", "fresh", "--chat", "devbox:alpha"}, `'name' 'fresh' '--chat' 'alpha'|`},
		{[]string{"name", "fresh", "--chat=devbox:alpha"}, `'name' 'fresh' '--chat=alpha'|`},
		{[]string{"new", "--engine", "codex", "--name", "devbox:builder"}, `'new' '--engine' 'codex' '--name' 'builder'|`},
		{[]string{"new", "--name=devbox:builder", "do it"}, `'new' '--name=builder' 'do it'|`},
		{[]string{"open", "devbox:alpha"}, `'open' 'alpha'|`},
	} {
		os.Remove(filepath.Join(dir, "log"))
		code, out, errOut := runCLI(t, "", row.args...)
		if code != 5 || out != "far says hi\n" || errOut != "far warns\n" {
			t.Errorf("%v = %d, %q, %q; want the far exit 5 and both streams", row.args, code, out, errOut)
		}
		prefix := sshHead
		if row.args[0] == "open" {
			prefix = "-t|" + sshHead
		}
		if got := sshLog(dir); got != prefix+`'crosschat' `+row.want+"\n" {
			t.Errorf("%v ran\n%s\nwant %s", row.args, got, prefix+`'crosschat' `+row.want)
		}
	}
}

func TestCallToSendsEachLinkedTargetOnItsMachine(t *testing.T) {
	dir := linked(t)
	answer(t, dir, "devbox", "out", "sent to alpha\n")
	answer(t, dir, "devbox", "exit", "0")
	code, out, errOut := runCLI(t, "", "call", "--to", "devbox:alpha,beta", "--wait", "5", "hi")
	if code != 4 || out != "sent to alpha\n" || errOut != "crosschat: no chat matches \"beta\"\n" {
		t.Errorf("call --to devbox:alpha,beta = %d, %q, %q; want the far report, the local refusal and exit 4", code, out, errOut)
	}
	if got, want := sshLog(dir), sshHead+`'crosschat' 'call' 'alpha' '--wait' '5' 'hi'|`+"\n"; got != want {
		t.Errorf("call --to ran\n%s\nwant %s", got, want)
	}
}

func TestAddressesThatStayLocalRunNoSsh(t *testing.T) {
	dir := linked(t)
	for _, row := range []struct {
		args []string
		err  string
	}{
		{[]string{"status", "mac:alpha"}, "crosschat: no chat matches \"alpha\"\n"},
		{[]string{"status", "other:alpha"}, "crosschat: no chat matches \"other:alpha\"\n"},
		{[]string{"status", "fix: tests"}, "crosschat: no chat matches \"fix: tests\"\n"},
	} {
		code, out, errOut := runCLI(t, "", row.args...)
		if code == 0 || out != "" || errOut != row.err {
			t.Errorf("%v = %d, %q, %q; want a local refusal %q", row.args, code, out, errOut, row.err)
		}
	}
	// --to with only this machine's receivers stays one local call: mac: is this machine.
	code, out, errOut := runCLI(t, "", "call", "--to", "mac:alpha,beta", "--", "--help")
	if code != 1 || out != "alpha: not sent: no chat matches \"alpha\"\nbeta: not sent: no chat matches \"beta\"\n" || errOut != "crosschat: call: 2 of 2 receivers did not take the message\n" {
		t.Errorf("call --to mac:alpha,beta -- --help = %d, %q, %q; want a local report and exit 1", code, out, errOut)
	}
	if got := sshLog(dir); got != "" {
		t.Errorf("ssh ran for local addresses: %s", got)
	}
	for _, row := range []struct {
		args []string
		err  string
	}{
		{[]string{"status", "devbox:"}, "crosschat status: devbox:: no chat after the link name\n"},
		{[]string{"call", "--file", "/x", "devbox:alpha", "hi"}, "crosschat call: --file names a file on this machine and does not cross a link; pass the message text\n"},
	} {
		if code, out, errOut := runCLI(t, "", row.args...); code != 2 || out != "" || errOut != row.err {
			t.Errorf("%v = %d, %q, %q; want 2 and %q", row.args, code, out, errOut, row.err)
		}
	}
	if got := sshLog(dir); got != "" {
		t.Errorf("ssh ran for a refused address: %s", got)
	}
}

func TestAnUnreachableLinkIsExit1NamingWhy(t *testing.T) {
	dir := linked(t)
	answer(t, dir, "devbox", "exit", "255")
	answer(t, dir, "devbox", "err", "ssh: connect to host devbox port 22: Connection refused\n")
	code, out, errOut := runCLI(t, "", "status", "devbox:alpha")
	if code != 1 || out != "" || errOut != "crosschat: link devbox unreachable: ssh: connect to host devbox port 22: Connection refused\n" {
		t.Errorf("unreachable = %d, %q, %q", code, out, errOut)
	}
}

func TestLsAddsEachLinksRowsAndNamesTheUnreachable(t *testing.T) {
	dir := linked(t)
	if code, _, errOut := runCLI(t, "", "link", "add", "down", "--host", "down"); code != 0 {
		t.Fatal(errOut)
	}
	answer(t, dir, "devbox", "out", `{"chats":[{"address":"builder","engine":"codex","state":"idle","directory":"/far/work"}]}`)
	answer(t, dir, "down", "exit", "255")
	answer(t, dir, "down", "err", "ssh: Connection refused\n")
	code, out, _ := runCLI(t, "", "ls", "--all", "--engine", "codex")
	const wantText = "no chats\ndevbox:builder  codex  idle  work\ndown: unreachable (ssh: Connection refused)\n"
	if code != 0 || out != wantText {
		t.Errorf("ls = %d, %q; want %q", code, out, wantText)
	}
	lines := strings.Split(strings.TrimSpace(sshLog(dir)), "\n")
	for _, line := range lines {
		host := "devbox"
		if strings.Contains(line, "|down|") {
			host = "down"
		}
		want := strings.Replace(sshHead, "devbox", host, 1) + `'crosschat' 'ls' '--json' '--no-links' '--all' '--engine' 'codex'|`
		if line != want {
			t.Errorf("remote ls ran\n%s\nwant %s", line, want)
		}
	}
	code, out, _ = runCLI(t, "", "ls", "--json")
	const wantJSON = `{
  "chats": [
    {
      "address": "devbox:builder",
      "directory": "/far/work",
      "engine": "codex",
      "machine": "devbox",
      "state": "idle"
    }
  ],
  "failures": [
    {
      "machine": "down",
      "error": "link down unreachable: ssh: Connection refused"
    }
  ],
  "killed_count": 0
}
`
	if code != 0 || out != wantJSON {
		t.Errorf("ls --json = %d\n%s\nwant\n%s", code, out, wantJSON)
	}
	os.Remove(filepath.Join(dir, "log"))
	if code, out, _ := runCLI(t, "", "ls", "--no-links"); code != 0 || out != "no chats\n" || sshLog(dir) != "" {
		t.Errorf("ls --no-links = %d, %q, ssh %q; want no chats and no ssh", code, out, sshLog(dir))
	}
}

func TestReplyViaReachesTheVerbAsThePlainAddressWithoutThatLink(t *testing.T) {
	linked(t)
	var errOut bytes.Buffer
	for _, row := range []struct{ via, want string }{{"lab:alpha", "alpha"}, {"devbox:alpha", "devbox:alpha"}} {
		ctx, rest, code, done := (verb{name: "call"}).routeLinks(context.Background(), env{stderr: &errOut}, []string{"call", "--reply-via", row.via, "beta", "hi"})
		got, ok := link.ReplyVia(ctx)
		if done || code != 0 || strings.Join(rest, " ") != "call beta hi" || !ok || got != row.want {
			t.Errorf("--reply-via %s = %v %d %v, reply %q %v; want call beta hi with reply %q", row.via, done, code, rest, got, ok, row.want)
		}
	}
}

func TestLinkVerbsEditTheFileAndKeepWhatTheyDoNotKnow(t *testing.T) {
	dir := fakeSSH(t)
	path, _ := link.Path()
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(`{"self":"mac","extra":true,"links":{"old":{"host":"oldhost","bin":"","key":1}}}`), 0o600)
	for _, row := range []struct {
		args []string
		code int
		out  string
		err  string
	}{
		{[]string{"link", "add", "devbox", "--host", "dev.example", "--bin", "/x/crosschat"}, 0, "", ""},
		{[]string{"link", "add", "devbox", "--host", "again"}, 1, "", "crosschat link add: a link named devbox exists (crosschat link rm devbox first)\n"},
		{[]string{"link", "add", "bad:name", "--host", "h"}, 2, "", "crosschat link add: \"bad:name\" is not a link name (letters, digits, _ . -, starting with a letter or digit)\n"},
		{[]string{"link", "rename", "old", "older"}, 0, "", ""},
		{[]string{"link", "ls"}, 0, "devbox  dev.example  /x/crosschat\nolder   oldhost\n", ""},
		{[]string{"link", "rm", "ghost"}, 4, "", "crosschat link rm: no link named ghost\n"},
		{[]string{"link", "self"}, 0, "mac\n", ""},
		{[]string{"link", "self", "laptop"}, 0, "", ""},
		{[]string{"link", "self"}, 0, "laptop\n", ""},
		{[]string{"link", "rm", "devbox"}, 0, "", ""},
	} {
		code, out, errOut := runCLI(t, "", row.args...)
		if code != row.code || out != row.out || errOut != row.err {
			t.Errorf("%v = %d, %q, %q; want %d, %q, %q", row.args, code, out, errOut, row.code, row.out, row.err)
		}
	}
	raw, _ := os.ReadFile(path)
	const want = `{
  "extra": true,
  "links": {
    "older": {
      "bin": "",
      "host": "oldhost",
      "key": 1
    }
  },
  "self": "laptop"
}
`
	if string(raw) != want {
		t.Errorf("links file:\n%s\nwant\n%s", raw, want)
	}
	answer(t, dir, "oldhost", "out", "crosschat 1.2.3\n")
	if code, out, _ := runCLI(t, "", "link", "test"); code != 0 || out != "older\toldhost\tok\tcrosschat 1.2.3\n" {
		t.Errorf("link test = %d, %q", code, out)
	}
	answer(t, dir, "oldhost", "exit", "255")
	answer(t, dir, "oldhost", "err", "ssh: no route\n")
	if code, out, _ := runCLI(t, "", "link", "test", "older"); code != 1 || out != "older\toldhost\tunreachable (ssh: no route)\n" {
		t.Errorf("link test of a dead link = %d, %q", code, out)
	}
}

func TestAMalformedLinksFileFailsOnlyWhatNeedsIt(t *testing.T) {
	linked(t)
	path, _ := link.Path()
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCLI(t, "", "status", "plain"); code != 4 || errOut != "crosschat: no chat matches \"plain\"\n" {
		t.Errorf("a plain address = %d, %q; want the local no-such-chat", code, errOut)
	}
	want := "crosschat: parse " + path + ": invalid character 'b' looking for beginning of object key string\n"
	if code, _, errOut := runCLI(t, "", "status", "devbox:alpha"); code != 1 || errOut != want {
		t.Errorf("a linked address = %d, %q; want %q", code, errOut, want)
	}
}

func TestCallAcrossALinkNamesTheDetectedCallerAsSender(t *testing.T) {
	dir := linked(t)
	reg, err := open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Record(context.Background(), registry.Event{Kind: registry.Start, Engine: "codex", SessionID: "s-sender", Name: "sender", NameSource: "user", Directory: "/work/sender"}); err != nil {
		t.Fatal(err)
	}
	reg.Close()
	t.Setenv("CODEX_THREAD_ID", "s-sender")
	for _, verb := range []string{"call", "ask"} {
		os.Remove(filepath.Join(dir, "log"))
		runCLI(t, "", verb, "devbox:alpha", "hi")
		if got, want := sshLog(dir), sshHead+`'crosschat' '`+verb+`' '--reply-via' 'mac:sender' 'alpha' 'hi'|`+"\n"; got != want {
			t.Errorf("%s ran\n%s\nwant %s", verb, got, want)
		}
	}
}
