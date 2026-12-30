package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestLoad(t *testing.T) {
	path, err := Path()
	if want := filepath.Join(os.Getenv("HOME"), ".config", "crosschat", "settings.json"); err != nil || path != want {
		t.Fatalf("Path = %q, %v; want %q", path, err, want)
	}
	if cfg, err := Load(); err != nil || len(cfg.Engines) != 0 {
		t.Fatalf("Load with no file = %v, %v; want no engines", cfg, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(path) })
	for _, tc := range []struct{ name, file, want, wantErr string }{
		{"filled", `{"engines":{"claude":{"bin":"~/bin/start","homes":{"1":"/h/1","work":"~/.claude-work"},"default":"work"},"codex":{"bin":"codex-next"}}}`,
			"map[claude:{" + os.Getenv("HOME") + "/bin/start map[1:/h/1 work:" + os.Getenv("HOME") + "/.claude-work] work} codex:{codex-next map[] }]", ""},
		{"empty object", `{}`, "map[]", ""},
		{"empty file", ``, "", "EOF"},
		{"cut short", `{"engines":`, "", "unexpected EOF"},
		{"another kind", `[]`, "", "json: cannot unmarshal array into Go value of type settings.Config"},
		{"two values", `{} {}`, "", "more than one JSON value"},
		{"misspelt key", `{"engines":{"claude":{"home":{}}}}`, "", `json: unknown field "home"`},
		{"unknown engine", `{"engines":{"vim":{}}}`, "", "engines.vim: want claude, codex, opencode or omp"},
		{"relative bin", `{"engines":{"codex":{"bin":"bin/codex"}}}`, "", `engines.codex.bin: "bin/codex" is neither a command nor an absolute path`},
		{"relative home", `{"engines":{"codex":{"homes":{"a":"x"}}}}`, "", `engines.codex.homes.a: "x" is not an absolute path`},
		{"name like a path", `{"engines":{"codex":{"homes":{"a/b":"/x"}}}}`, "", `engines.codex.homes: "a/b" is not a name (letters, digits, _ . @ -, starting with a letter or digit)`},
		{"default of no home", `{"engines":{"codex":{"homes":{"a":"/x"},"default":"b"}}}`, "", `engines.codex.default: "b" is none of its homes`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load()
			if tc.wantErr != "" {
				if want := "settings file " + path + ": " + tc.wantErr; err == nil || err.Error() != want {
					t.Fatalf("Load = %v; want %q", err, want)
				}
				return
			}
			if got := fmt.Sprint(cfg.Engines); err != nil || got != tc.want {
				t.Fatalf("Load = %s, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestHomeIsANameOrAPath(t *testing.T) {
	named := Engine{Homes: map[string]string{"1": "/h/1", "work": "/h/w"}}
	for _, tc := range []struct {
		e                   Engine
		text, want, wantErr string
	}{
		{named, "work", "/h/w", ""},
		{named, "/other", "/other", ""},
		{named, "./work", "./work", ""},
		{named, "2", "", `no home is named "2": want 1, work, or a path`},
		{Engine{}, "work", "work", ""},
	} {
		got, err := tc.e.Home(tc.text)
		text := ""
		if err != nil {
			text = err.Error()
		}
		if got != tc.want || text != tc.wantErr {
			t.Errorf("Home(%q) = %q, %q; want %q, %q", tc.text, got, text, tc.want, tc.wantErr)
		}
	}
}
