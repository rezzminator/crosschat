package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/paths"
)

// errorText bounds the last message an errors row quotes.
const errorText = 200

// accessWrite is access(2)'s W_OK: the doctor asks, and writes nothing.
const accessWrite = 2

type logRow struct {
	TS    time.Time `json:"ts"`
	Event string    `json:"event"`
	Msg   string    `json:"msg"`
}

// logChecks are the plugin doctor contract's base checks: the log folder, the
// errors and warnings logged since, the writers' locks and the files' size.
func logChecks(since time.Time) []Row {
	dir, err := paths.LogDir()
	if err != nil {
		return []Row{{"FAIL", "log-dir", "could not resolve the log folder: " + err.Error(), ""}}
	}
	from := "since " + since.UTC().Format(time.RFC3339)
	rows := []Row{logDir(dir)}
	rows = append(rows, errorRows(dir, from, since)...)
	warnings, bad, err := readLog(dir, "warnings.jsonl", since)
	switch {
	case err != nil:
		rows = append(rows, Row{"WARN", "warnings", "could not read the log: " + err.Error(), ""})
	case bad > 0:
		rows = append(rows, Row{"WARN", "warnings", fmt.Sprintf("%d lines of %s are no log row", bad, filepath.Join(dir, "warnings.jsonl")), ""})
	default:
		rows = append(rows, Row{"ok", "warnings", fmt.Sprintf("%d warning rows %s", len(warnings), from), ""})
	}
	return append(rows, Row{"ok", "lock", "the log takes no lock", ""}, logSize(dir))
}

func logDir(dir string) Row {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Row{"ok", "log-dir", dir + " no rows yet", ""}
	case err != nil:
		return Row{"FAIL", "log-dir", "could not look at " + dir + ": " + err.Error(), ""}
	case !info.IsDir() || syscall.Access(dir, accessWrite) != nil:
		return Row{"FAIL", "log-dir", dir + " is not a writable folder", "make " + dir + " a folder this user can write"}
	}
	return Row{"ok", "log-dir", dir + " writable", ""}
}

// readFile reads one level file; tests replace it.
var readFile = os.ReadFile

// readLog is the rows of dir's level file and its .1 since, and how many lines
// of them are no row. A writer rotating between the two reads would hide what
// it moved, so a changed .1 is read again.
func readLog(dir, name string, since time.Time) (rows []logRow, bad int, err error) {
	rotated := filepath.Join(dir, name+".1")
	for try := 0; ; try++ {
		before, _ := os.Stat(rotated) // nil: none, or the read below says why
		rows, bad, err = readLevel(dir, name, since)
		after, _ := os.Stat(rotated)
		same := before == nil && after == nil || before != nil && after != nil && os.SameFile(before, after)
		if err != nil || same || try == 2 {
			return rows, bad, err
		}
	}
}

// readLevel is one read of readLog. A line that is no row carries no time: the
// rows are appended in order, so one followed by a row older than since is
// older too and is not counted.
func readLevel(dir, name string, since time.Time) (rows []logRow, bad int, err error) {
	unplaced := 0
	for _, file := range []string{name + ".1", name} {
		raw, err := readFile(filepath.Join(dir, file))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		for _, line := range bytes.Split(raw, []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var r logRow
			switch {
			case json.Unmarshal(line, &r) != nil || r.TS.IsZero():
				unplaced++
			case r.TS.Before(since):
				unplaced = 0
			default:
				bad, unplaced = bad+unplaced, 0
				rows = append(rows, r)
			}
		}
	}
	return rows, bad + unplaced, nil
}

// errorRows is one row per event of the errors logged since.
func errorRows(dir, from string, since time.Time) []Row {
	path := filepath.Join(dir, "errors.jsonl")
	logged, bad, err := readLog(dir, "errors.jsonl", since)
	if err != nil {
		return []Row{{"WARN", "errors", "could not read the log: " + err.Error(), ""}}
	}
	count, last := map[string]int{}, map[string]logRow{}
	var events []string
	for _, r := range logged {
		if count[r.Event] == 0 {
			events = append(events, r.Event)
		}
		count[r.Event]++
		last[r.Event] = r
	}
	slices.Sort(events)
	var rows []Row
	for _, event := range events {
		msg := []rune(last[event].Msg)
		msg = msg[:min(len(msg), errorText)]
		rows = append(rows, Row{"WARN", "errors", fmt.Sprintf("%d %s rows %s, last %s: %s", count[event], event, from, last[event].TS.UTC().Format(time.RFC3339), string(msg)), "see " + path})
	}
	if bad > 0 {
		rows = append(rows, Row{"WARN", "errors", fmt.Sprintf("%d lines of %s are no log row", bad, path), ""})
	}
	if len(rows) == 0 {
		rows = []Row{{"ok", "errors", "none " + from, ""}}
	}
	return rows
}

func logSize(dir string) Row {
	for _, name := range []string{"errors.jsonl", "warnings.jsonl", "info.jsonl", "debug.jsonl"} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Row{"WARN", "log-size", "could not look at " + path + ": " + err.Error(), ""}
		}
		if info.Size() > jsonlog.CapBytes/5*4 {
			return Row{"WARN", "log-size", fmt.Sprintf("%s is over 80%% of %d MiB", path, jsonlog.CapBytes>>20), ""}
		}
	}
	return Row{"ok", "log-size", fmt.Sprintf("every level file under 80%% of %d MiB", jsonlog.CapBytes>>20), ""}
}
