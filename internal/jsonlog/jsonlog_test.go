package jsonlog

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// setup points the log at a fresh directory and captures the screen.
func setup(t *testing.T) (dir string, screenOut *bytes.Buffer) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("PLUGIN_LOG_DIR", dir)
	screenOut = &bytes.Buffer{}
	oldScreen, oldVersion := screen, Version
	screen, Version, failing = screenOut, "1.2.3", false
	t.Cleanup(func() { screen, Version, failing = oldScreen, oldVersion, false })
	return filepath.Join(dir, "crosschat"), screenOut
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

var stamp = regexp.MustCompile(`^\{"ts":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z",`)

func TestRowsCarryTheLawKeysInOrder(t *testing.T) {
	pid := os.Getpid()
	for _, row := range []struct {
		name, file string
		log        func()
		want       string
	}{
		{"error with session and error value", "errors.jsonl",
			func() {
				Error("hook", "open registry", "session_id", "s1", "error", errors.New("boom"), "engine", "claude")
			},
			`"plugin":"crosschat","version":"1.2.3","level":"error","event":"hook","msg":"open registry","where":"jsonlog_test.go:LINE","session":"s1","detail":{"engine":"claude","error":"boom","pid":PID}}`},
		{"info without session", "info.jsonl",
			func() { Info("watch", "started", "n", 3) },
			`"plugin":"crosschat","version":"1.2.3","level":"info","event":"watch","msg":"started","where":"jsonlog_test.go:LINE","detail":{"n":3,"pid":PID}}`},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir, _ := setup(t)
			row.log()
			got := strings.TrimSuffix(readFile(t, filepath.Join(dir, row.file)), "\n")
			if !stamp.MatchString(got) {
				t.Fatalf("row %q has no ts first", got)
			}
			got = stamp.ReplaceAllString(got, "")
			got = regexp.MustCompile(`jsonlog_test\.go:\d+`).ReplaceAllString(got, "jsonlog_test.go:LINE")
			want := strings.ReplaceAll(row.want, "PID", strconv.Itoa(pid))
			if got != want {
				t.Fatalf("row:\n got %s\nwant %s", got, want)
			}
		})
	}
}

// sparse creates path at size bytes without writing them.
func sparse(path string, size int64) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}

func TestLogDirectoryChoice(t *testing.T) {
	t.Run("PLUGIN_LOG_DIR", func(t *testing.T) {
		dir, _ := setup(t)
		Info("c", "m")
		if _, err := os.Stat(filepath.Join(dir, "info.jsonl")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("home default", func(t *testing.T) {
		setup(t)
		home := t.TempDir()
		t.Setenv("PLUGIN_LOG_DIR", "")
		t.Setenv("CROSSCHAT_STATE", "")
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("HOME", home)
		Info("c", "m")
		path := filepath.Join(home, ".local", "state", "crosschat", "logs", "info.jsonl")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		dirInfo, _ := os.Stat(filepath.Dir(path))
		if info.Mode().Perm() != 0o600 || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("modes file %v dir %v; want 0600 and 0700", info.Mode().Perm(), dirInfo.Mode().Perm())
		}
	})
}

func TestRowIsCappedAt4096Bytes(t *testing.T) {
	dir, _ := setup(t)
	Info("c", strings.Repeat("x", 10000), "k", strings.Repeat("y", 10000))
	got := readFile(t, filepath.Join(dir, "info.jsonl"))
	if len(got) != RowMaxBytes {
		t.Fatalf("row is %d bytes, want %d", len(got), RowMaxBytes)
	}
	if !strings.Contains(got, `"detail":{"bytes":`) || !strings.Contains(got, `"truncated":true`) {
		t.Fatalf("detail not replaced by the truncation marker: %.200s", got)
	}
}

func TestRotationBoundary(t *testing.T) {
	for _, row := range []struct {
		name    string
		size    int64
		rotated bool
	}{{"one under", CapBytes - 1, false}, {"at", CapBytes, false}, {"over", CapBytes + 1, true}} {
		t.Run(row.name, func(t *testing.T) {
			dir, _ := setup(t)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := sparse(filepath.Join(dir, "errors.jsonl"), row.size); err != nil {
				t.Fatal(err)
			}
			Info("c", "m") // another level must not rotate errors.jsonl
			Error("c", "m")
			_, err := os.Stat(filepath.Join(dir, "errors.jsonl.1"))
			if (err == nil) != row.rotated {
				t.Fatalf("errors.jsonl.1 exists = %v, want %v", err == nil, row.rotated)
			}
			if row.rotated {
				capped := readFile(t, filepath.Join(dir, "warnings.jsonl"))
				want := `"level":"warning","event":"log-capped","msg":"level file exceeded 20971520 bytes; moved aside","where":"jsonlog.go:store","detail":{"file":"errors.jsonl"}}` + "\n"
				if stamp.ReplaceAllString(capped, "") != `"plugin":"crosschat","version":"1.2.3",`+want {
					t.Fatalf("warnings.jsonl = %s", capped)
				}
			}
		})
	}
}

func TestDebugCapRowStaysInTheNewDebugFile(t *testing.T) {
	dir, _ := setup(t)
	os.MkdirAll(dir, 0o700)
	if err := sparse(filepath.Join(dir, "debug.jsonl"), CapBytes+1); err != nil {
		t.Fatal(err)
	}
	write("debug", "c", "m", nil)
	got := readFile(t, filepath.Join(dir, "debug.jsonl"))
	if strings.Count(got, `"event":"log-capped"`) != 1 || !strings.Contains(got, `"level":"debug","event":"log-capped"`) {
		t.Fatalf("debug.jsonl = %s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "warnings.jsonl")); err == nil {
		t.Fatal("debug cap row leaked into warnings.jsonl")
	}
}

func TestScreenGetsErrorsAndOneLinePerFailingStreak(t *testing.T) {
	dir, out := setup(t)
	if err := os.WriteFile(filepath.Dir(dir)+"/blocker", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// PLUGIN_LOG_DIR below a regular file: the directory cannot be created.
	t.Setenv("PLUGIN_LOG_DIR", filepath.Join(filepath.Dir(dir), "blocker"))
	Info("c", "first")
	Info("c", "second")
	if got := strings.Count(out.String(), "log failing"); got != 1 {
		t.Fatalf("failing lines = %d, want 1; screen %q", got, out.String())
	}
	if strings.Contains(out.String(), "first") {
		t.Fatalf("info row reached the screen: %q", out.String())
	}
	Error("c", "bad")
	if !strings.Contains(out.String(), "crosschat: c: bad\n") {
		t.Fatalf("error row missing from screen: %q", out.String())
	}
	// A success re-arms the line.
	t.Setenv("PLUGIN_LOG_DIR", dir)
	Info("c", "ok")
	t.Setenv("PLUGIN_LOG_DIR", filepath.Join(filepath.Dir(dir), "blocker"))
	before := strings.Count(out.String(), "log failing")
	Info("c", "again")
	if after := strings.Count(out.String(), "log failing"); after != before+1 {
		t.Fatalf("failing lines %d -> %d, want one more after a success", before, after)
	}
}
