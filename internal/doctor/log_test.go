package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogChecksReadTheRowsSinceTheCutoff(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PLUGIN_LOG_DIR", root)
	dir := filepath.Join(root, "crosschat")
	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	check := func(name, want string) {
		t.Helper()
		var got []string
		for _, r := range logChecks(since) {
			got = append(got, r.String())
		}
		if out := strings.Join(got, "\n"); out != want {
			t.Errorf("%s:\n%s\nwant\n%s", name, out, want)
		}
	}
	at := " since 2026-01-02T00:00:00Z"
	const lock = "ok lock: the log takes no lock\n"
	check("no folder", "ok log-dir: "+dir+" no rows yet\nok errors: none"+at+"\nok warnings: 0 warning rows"+at+"\n"+lock+"ok log-size: every level file under 80% of 20 MiB")
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("errors.jsonl.1", "not json, older than the cutoff\n"+`{"ts":"2026-01-01T23:59:59.000Z","event":"waker","msg":"old"}`+"\n"+`{"ts":"2026-01-02T00:00:00.000Z","event":"waker","msg":"first"}`+"\n")
	write("errors.jsonl", `{"ts":"2026-01-02T03:00:00.000Z","event":"waker","msg":"pass\nfailed"}`+"\nnot json\n")
	write("warnings.jsonl", `{"ts":"2026-01-02T01:00:00.000Z","event":"log-capped","msg":"x"}`+"\n")
	write("info.jsonl", strings.Repeat("x", 17<<20))
	check("rows", "ok log-dir: "+dir+" writable\n"+
		"WARN errors: 2 waker rows"+at+", last 2026-01-02T03:00:00Z: pass failed — fix: see "+filepath.Join(dir, "errors.jsonl")+"\n"+
		"WARN errors: 1 lines of "+filepath.Join(dir, "errors.jsonl")+" are no log row\n"+
		"ok warnings: 1 warning rows"+at+"\n"+lock+
		"WARN log-size: "+filepath.Join(dir, "info.jsonl")+" is over 80% of 20 MiB")
}

func TestReadLogKeepsTheRowsARotationMovesMidRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "errors.jsonl")
	if err := os.WriteFile(path, []byte(`{"ts":"2026-01-02T00:00:00.000Z","event":"waker","msg":"moved"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := readFile
	t.Cleanup(func() { readFile = read })
	rotated := false
	readFile = func(name string) ([]byte, error) {
		raw, err := read(name)
		if !rotated && name == path+".1" { // the writer rotates once .1 was read
			rotated = true
			if err := os.Rename(path, path+".1"); err != nil {
				t.Fatal(err)
			}
		}
		return raw, err
	}
	rows, bad, err := readLog(dir, "errors.jsonl", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || bad != 0 || len(rows) != 1 || rows[0].Msg != "moved" {
		t.Fatalf("readLog = %v, %d bad, %v; want the moved row", rows, bad, err)
	}
}

func TestRunKeepsTheDoctorContractWhenItCannotRun(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errs strings.Builder
	code := Run(context.Background(), &out, &errs, false, "1.2.3", filepath.Join(blocker, "crosschat.db"), time.Time{})
	if code != 2 || !strings.HasPrefix(errs.String(), "doctor: database: ") {
		t.Fatalf("Run = %d, stderr %q; want 2 and the database cause", code, errs.String())
	}
}
