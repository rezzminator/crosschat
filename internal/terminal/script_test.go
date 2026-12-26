package terminal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/paths"
)

// A launch line past what one tmux message carries still starts, its argv and
// environment byte for byte, and leaves no script behind.
func TestTmuxStartsALaunchLineOfAnyLength(t *testing.T) {
	server(t)
	t.Setenv("CROSSCHAT_STATE", t.TempDir())
	scripts, err := paths.LaunchDir()
	if err != nil {
		t.Fatal(err)
	}
	left := func() int {
		entries, err := os.ReadDir(scripts)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return len(entries)
	}
	const odd = "it's \"q\" $HOME `x` \\n %s ; | & é 日本\nsecond line\n"
	ctx := context.Background()
	dir := t.TempDir()
	pane := spawn(t, []string{"sleep", "60"}, "")
	for _, row := range []struct {
		name     string
		size     int // of the command's arguments as tmux takes them
		script   bool
		respawn  bool
		envBytes int
	}{
		{"spawn at the limit", inlineMax, false, false, 0},
		{"spawn one over", inlineMax + 1, true, false, 0},
		{"spawn well over", 50_000, true, false, 20_000},
		{"respawn at the limit", inlineMax, false, true, 0},
		{"respawn well over", 50_000, true, true, 20_000},
	} {
		out := filepath.Join(t.TempDir(), "out")
		value := odd + strings.Repeat("v", row.envBytes)
		cmd := Command{Dir: dir, Env: map[string]string{"CC_ODD": value, "CC_EMPTY": "", "CC_OUT": out},
			Argv: []string{"/bin/sh", "-c", `printf '%s\0' "$@" "$CC_ODD" "${CC_EMPTY-unset}" "$PWD" >"$CC_OUT.part"; mv "$CC_OUT.part" "$CC_OUT"; sleep 60`, "sh", odd, "", ""}}
		size := len("-c") + 1 + len(dir) + 1
		for k, v := range cmd.Env {
			size += len("-e") + 1 + len(k+"="+v) + 1
		}
		for _, a := range cmd.Argv {
			size += len(a) + 1
		}
		pad := strings.Repeat("p", row.size-size)
		cmd.Argv[len(cmd.Argv)-1] = pad
		var ref Ref
		if row.respawn {
			ref, err = tmuxBackend{}.Respawn(ctx, pane, cmd)
		} else {
			ref, err = tmuxBackend{}.Spawn(ctx, cmd, "long", "")
		}
		if err != nil {
			t.Fatalf("%s: %.300v", row.name, err)
		}
		var got []byte
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if got, err = os.ReadFile(out); err == nil {
				break
			}
		}
		want := strings.Join([]string{odd, "", pad, value, "", dir}, "\x00") + "\x00"
		if string(got) != want {
			t.Fatalf("%s: the program got %d bytes (%v), want %d; got %.200q in %s", row.name, len(got), err, len(want), got, out)
		}
		socket, id, _ := splitRef(ref)
		started, err := run(ctx, serverOf(socket), "display-message", "-p", "-t", id, "#{pane_start_command}")
		if err != nil {
			t.Fatal(err)
		}
		if via := strings.Contains(started, scripts); via != row.script {
			t.Errorf("%s: started through a script = %v; want %v (%.200s)", row.name, via, row.script, started)
		}
		if n := left(); n != 0 {
			t.Errorf("%s: %d scripts left in %s", row.name, n, scripts)
		}
	}
	if info, err := os.Stat(scripts); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the script folder = %v, %v; want mode 0700", info, err)
	}

	long := Command{Argv: []string{"cat", strings.Repeat("x", inlineMax)}}
	socket, _, _ := splitRef(pane)
	if _, err := (tmuxBackend{}).Respawn(ctx, Ref("tmux:"+socket+":%999"), long); err == nil || left() != 0 {
		t.Errorf("Respawn of no pane = %.100v, %d scripts left; want an error and none", err, left())
	}
	long.Env = map[string]string{"a.b": "secret"}
	want := `terminal: environment name "a.b" cannot be set for a launch line this long`
	if _, err := (tmuxBackend{}).Spawn(ctx, long, "long", ""); err == nil || err.Error() != want || left() != 0 {
		t.Errorf("Spawn with a name no shell sets = %.200v, %d scripts left; want %s", err, left(), want)
	}
	long.Env = nil
	t.Setenv("CROSSCHAT_TMUX_SOCKET", filepath.Join(t.TempDir(), "no", "such", "socket"))
	if _, err := (tmuxBackend{}).Spawn(ctx, long, "long", ""); err == nil || left() != 0 {
		t.Errorf("Spawn on no server = %.100v, %d scripts left; want an error and none", err, left())
	}
}

// A held program that dies at once leaves its pane, dead, for the caller to read; any other is gone with it.
func TestTmuxHoldsTheScreenOfAProgramThatDiesAtOnce(t *testing.T) {
	server(t)
	spawn(t, []string{"sleep", "60"}, "") // keeps the server
	ctx := context.Background()
	for _, hold := range []bool{true, false} {
		ref, err := (tmuxBackend{}).Spawn(ctx, Command{Argv: []string{"/bin/sh", "-c", "exit 3"}, Hold: hold}, "dies", "own")
		if err != nil {
			t.Fatal(err)
		}
		socket, pane, _ := splitRef(ref)
		var panes string
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if panes, err = run(ctx, serverOf(socket), "list-panes", "-a", "-F", "#{pane_id}=#{pane_dead}"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(panes, pane+"=0") {
				break
			}
		}
		if got := strings.Contains(panes, pane+"=1"); got != hold {
			t.Errorf("hold %v: the panes are %q; want %s kept = %v", hold, panes, pane, hold)
		}
		if hold {
			if _, err := run(ctx, serverOf(socket), "kill-session", "-t", "=own"); err != nil {
				t.Fatal(err)
			}
		}
	}
}
