// Package jsonlog is the one log writer, following the plugin logging law
// (plugins/CLAUDE.md § Logging): level files under paths.LogDir, one JSON row
// per line bounded to RowMaxBytes, rotation past CapBytes. A log that cannot be
// written never fails the caller: crosschat runs inside engine hooks. The
// screen (stderr) gets error rows and one line per failing streak.
package jsonlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/rezzminator/crosschat/internal/paths"
)

const (
	// CapBytes is the size past which a level file moves aside to .1.
	CapBytes = 20971520
	// Keep is how many rotated generations a level file keeps (.1 newest).
	Keep = 5
	// RowMaxBytes bounds one row, its newline included.
	RowMaxBytes = 4096
)

// Version is the running release version, set by main; "unknown" until then.
var Version = "unknown"

var (
	mu      sync.Mutex
	screen  io.Writer = os.Stderr
	failing bool
)

type row struct {
	TS      string `json:"ts"`
	Plugin  string `json:"plugin"`
	Version string `json:"version"`
	Level   string `json:"level"`
	Event   string `json:"event"`
	Msg     string `json:"msg"`
	Where   string `json:"where"`
	Session string `json:"session,omitempty"`
	Detail  any    `json:"detail,omitempty"`
}

var levelFiles = map[string]string{"error": "errors.jsonl", "warning": "warnings.jsonl", "info": "info.jsonl", "debug": "debug.jsonl"}

// Error logs at level error; fields are key, value pairs.
func Error(component, msg string, fields ...any) { write("error", component, msg, fields) }

// Info logs at level info.
func Info(component, msg string, fields ...any) { write("info", component, msg, fields) }

func write(level, component, msg string, fields []any) {
	r := row{TS: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), Plugin: "crosschat", Version: Version, Level: level, Event: component, Msg: msg}
	if r.Version == "" {
		r.Version = "unknown"
	}
	if _, file, line, ok := runtime.Caller(2); ok {
		r.Where = fmt.Sprintf("%s:%d", filepath.Base(file), line)
	}
	detail := map[string]any{"pid": os.Getpid()}
	for i := 0; i+1 < len(fields); i += 2 {
		key := fmt.Sprint(fields[i])
		value := fields[i+1]
		if e, ok := value.(error); ok {
			value = e.Error()
		}
		if key == "session" || key == "session_id" {
			r.Session = fmt.Sprint(value)
			continue
		}
		detail[key] = value
	}
	r.Detail = detail
	mu.Lock()
	defer mu.Unlock()
	if level == "error" {
		fmt.Fprintf(screen, "crosschat: %s: %s\n", component, msg)
	}
	dir, err := paths.LogDir()
	if err != nil {
		fail(fmt.Errorf("log is off: %w", err))
		return
	}
	if err := store(dir, r); err != nil {
		fail(err)
		return
	}
	failing = false
}

// fail says once per failing streak that the log is off or failing.
func fail(err error) {
	if !failing {
		fmt.Fprintf(screen, "crosschat: log failing: %v\n", err)
	}
	failing = true
}

func store(dir string, r row) error {
	raw, err := encode(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create the log directory: %w", err)
	}
	name := levelFiles[r.Level]
	path := filepath.Join(dir, name)
	rotated, err := rotate(path)
	if err != nil {
		return err
	}
	if rotated {
		// A cap row goes to warnings.jsonl, which may itself be full; the debug ring keeps its own.
		target, level := "warnings.jsonl", "warning"
		if name == "debug.jsonl" {
			target, level = name, "debug"
		} else if name != target {
			full, err := rotate(filepath.Join(dir, target))
			if err != nil {
				return err
			}
			if full {
				if err := appendCapped(dir, r, target, target, level); err != nil {
					return err
				}
			}
		}
		if err := appendCapped(dir, r, name, target, level); err != nil {
			return err
		}
	}
	return appendFile(path, raw)
}

func appendCapped(dir string, source row, file, target, level string) error {
	raw, err := encode(row{TS: source.TS, Plugin: "crosschat", Version: source.Version, Level: level, Event: "log-capped", Msg: fmt.Sprintf("level file exceeded %d bytes; moved aside", CapBytes), Where: "jsonlog.go:store", Session: source.Session, Detail: map[string]string{"file": file}})
	if err != nil {
		return err
	}
	return appendFile(filepath.Join(dir, target), raw)
}

// encode renders r with its newline in at most RowMaxBytes: an oversized row's
// detail becomes {truncated, bytes}, then msg, session, where, event, plugin shorten.
func encode(r row) ([]byte, error) {
	raw, err := marshal(r)
	if err != nil || len(raw) <= RowMaxBytes {
		return raw, err
	}
	r.Detail = map[string]any{"truncated": true, "bytes": len(raw)}
	for _, field := range []*string{&r.Msg, &r.Session, &r.Where, &r.Event, &r.Plugin} {
		whole := []rune(*field)
		low, high := 0, len(whole)
		for low < high {
			middle := (low + high + 1) / 2
			*field = string(whole[:middle])
			candidate, err := marshal(r)
			if err != nil {
				return nil, err
			}
			if len(candidate) <= RowMaxBytes {
				low = middle
			} else {
				high = middle - 1
			}
		}
		*field = string(whole[:low])
		if raw, err = marshal(r); err != nil || len(raw) <= RowMaxBytes {
			return raw, err
		}
	}
	return raw, nil
}

func marshal(r row) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return nil, fmt.Errorf("encode log row %s: %w", r.Event, err)
	}
	return buf.Bytes(), nil
}

// rotate moves path to .1 (older generations up to .5) when it is past CapBytes.
func rotate(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if info.Size() <= CapBytes {
		return false, nil
	}
	for n := Keep - 1; n >= 1; n-- {
		from := fmt.Sprintf("%s.%d", path, n)
		if err := os.Rename(from, fmt.Sprintf("%s.%d", path, n+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("rotate %s: %w", from, err)
		}
	}
	if err := os.Rename(path, path+".1"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("rotate %s: %w", path, err)
	}
	return true, nil
}

func appendFile(path string, raw []byte) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	n, writeErr := file.Write(raw)
	if writeErr == nil && n != len(raw) {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("append %s: %w", path, err)
	}
	return nil
}
