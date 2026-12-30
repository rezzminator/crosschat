package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/settings"
)

// writeSettings makes text the settings file of this test and returns its path.
func writeSettings(t *testing.T, text string) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := settings.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAChatStartsOnTheNamedHomeElseItsCallers(t *testing.T) {
	const file = `{"engines":{"claude":{"bin":"/opt/start","homes":{"1":"/h/1","2":"/h/2"},"default":"1"}}}`
	broken := func(path string) string {
		return "settings file " + path + ": unexpected EOF"
	}
	for _, tc := range []struct {
		name, file, tool, args string
		caller                 *registry.Chat
		env                    string // CLAUDE_CONFIG_DIR of this process
		home, bin              string // what the chat starts with, "" for no home variable
		wantErr                func(path string) string
	}{
		{name: "named", file: file, args: `"home":"2"`, caller: &registry.Chat{Engine: "claude", Home: "/h/1"}, home: "/h/2", bin: "/opt/start"},
		{name: "a path", file: file, args: `"home":"/h/9"`, home: "/h/9", bin: "/opt/start"},
		{name: "none: the caller's", file: file, caller: &registry.Chat{Engine: "claude", Home: "/h/2"}, home: "/h/2", bin: "/opt/start"},
		{name: "none: the caller's variable", file: file, env: "/h/2", home: "/h/2", bin: "/opt/start"},
		{name: "none: a caller on the engine's own home", file: file, caller: &registry.Chat{Engine: "claude", Home: filepath.Join(os.Getenv("HOME"), ".claude")}, bin: "/opt/start"},
		{name: "none: a caller of another engine", file: file, caller: &registry.Chat{Engine: "codex", Home: "/h/x"}, home: "/h/1", bin: "/opt/start"},
		{name: "none: no calling chat", file: file, home: "/h/1", bin: "/opt/start"},
		{name: "a binary of its own", file: file, args: `"bin":"/opt/mine"`, home: "/h/1", bin: "/opt/mine"},
		{name: "a variable of its own", file: file, args: `"env":{"CLAUDE_CONFIG_DIR":"/h/e"}`, home: "/h/e", bin: "/opt/start"},
		{name: "an unknown name", file: file, args: `"home":"3"`, wantErr: func(string) string { return `new: no home is named "3": want 1, 2, or a path` }},
		{name: "a broken file", file: `{"engines":`, bin: "claude"},
		{name: "a broken file and a path", file: `{"engines":`, args: `"home":"/h/9"`, home: "/h/9", bin: "claude"},
		{name: "a broken file and a name", file: `{"engines":`, args: `"home":"2"`, wantErr: func(path string) string { return `new: home "2": ` + broken(path) }},
		{name: "a file of no engine", file: `{}`, args: `"home":"rel"`, home: "rel", bin: "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, _ := fleet(t)
			term := &fakeTerminal{}
			withFakes(t, term)
			path := writeSettings(t, tc.file)
			t.Setenv("CLAUDE_CONFIG_DIR", tc.env)
			ctx := address.WithSelf(context.Background(), func(context.Context, *registry.Registry) (*registry.Chat, error) {
				if tc.caller == nil {
					return nil, errors.New("not a chat")
				}
				return tc.caller, nil
			})
			args := `{"name":"h1","directory":"/work/h"`
			if tc.args != "" {
				args += "," + tc.args
			}
			_, err := Run(ctx, reg, nil, "new", []byte(args+"}"))
			if tc.wantErr != nil {
				if err == nil || err.Error() != tc.wantErr(path) {
					t.Fatalf("new = %v; want %q", err, tc.wantErr(path))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c := byName(t, reg, "h1")
			env, given := "", ""
			if tc.home != "" {
				env, given = "CLAUDE_CONFIG_DIR="+tc.home+" ", "CLAUDE_CONFIG_DIR"
			}
			expect(t, "spawn", term.took(), []string{fmt.Sprintf("spawn fake:1 title=h1 space= dir=/work/h env=[%sCODEX_THREAD_ID= CROSSCHAT_CHAT=%s CROSSCHAT_ENV=%s CROSSCHAT_SESSION= PI_SESSION_FILE= PI_SESSION_ID=] %s --session-id %s -n h1", env, c.ChatID, given, tc.bin, c.ChatID)})
		})
	}
}

func TestReloadAndBranchTakeANamedHome(t *testing.T) {
	writeSettings(t, `{"engines":{"claude":{"homes":{"2":"/h/2"}}}}`)
	reg, _ := fleet(t)
	withFakes(t, &fakeTerminal{})
	for _, step := range []struct{ tool, args, err string }{
		{"new", `{"name":"r1","directory":"/work/h","home":"/h/1"}`, ""},
		{"branch", `{"chat":"alpha","name":"b1","home":"2"}`, ""},
		{"branch", `{"chat":"alpha","name":"b2","home":"3"}`, `branch: no home is named "3": want 2, or a path`},
		{"end", `{"chat":"r1"}`, ""},
		{"reload", `{"chat":"r1","home":"3"}`, `reload: no home is named "3": want 2, or a path`},
		{"reload", `{"chat":"r1","home":"2"}`, ""},
	} {
		if _, err := run(t, reg, nil, step.tool, step.args); fmt.Sprint(err) != fmt.Sprint(errOf(step.err)) {
			t.Fatalf("%s %s = %v; want %q", step.tool, step.args, err, step.err)
		}
	}
	if got := byName(t, reg, "r1").Home; got != "/h/2" {
		t.Errorf("r1's home after reload = %q; want /h/2", got)
	}
	for _, name := range []string{"r1", "b1"} {
		if got := byName(t, reg, name).Launch; !strings.Contains(got, `"env":{"CLAUDE_CONFIG_DIR":"/h/2"}`) {
			t.Errorf("%s starts with %s; want CLAUDE_CONFIG_DIR=/h/2", name, got)
		}
	}
}

func errOf(text string) error {
	if text == "" {
		return nil
	}
	return errors.New(text)
}

func TestListedNamesTheHomes(t *testing.T) {
	homeOf := func(specs []Spec) string {
		for _, s := range specs {
			if s.Name == "new" {
				_, rest, _ := strings.Cut(string(s.InputSchema), `"home":{"type":"string","description":"`)
				said, _, _ := strings.Cut(rest, `"`)
				return said
			}
		}
		return "no new tool"
	}
	for _, tc := range []struct{ file, want string }{
		{`{}`, homeText},
		{`{"engines":`, homeText},
		{`{"engines":{"codex":{"homes":{"x":"/x"}},"claude":{"homes":{"1":"/1","2":"/2"},"default":"2"}}}`, homeText + " By name: claude 1, 2 (default); codex x."},
	} {
		writeSettings(t, tc.file)
		if got := homeOf(Listed()); got != tc.want {
			t.Errorf("home with %s = %q; want %q", tc.file, got, tc.want)
		}
	}
	if got := homeOf(Specs); got != homeText {
		t.Errorf("Listed changed Specs: %q", got)
	}
}
