package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// fileSource is a JSONL transcript read forward. It keeps what it parsed and
// where it stopped, so a follow reads only the new lines. A final line with no
// newline counts once it is valid JSON; until then its writer is mid-append.
type fileSource struct {
	path    string
	parse   func(line []byte) []Entry
	offset  int64
	entries []Entry
}

func statFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("open transcript: %s is not a regular file", path)
	}
	return nil
}

// Entries implements Source. The returned slice is the source's own: read it, never change it.
func (s *fileSource) Entries(from int) ([]Entry, int, error) {
	f, err := os.Open(s.path)
	if err != nil {
		return nil, 0, fmt.Errorf("read transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("read transcript %s: %w", s.path, err)
	}
	if info.Size() < s.offset { // replaced by a shorter file: start over
		s.offset, s.entries = 0, nil
	}
	if _, err := f.Seek(s.offset, io.SeekStart); err != nil {
		return nil, 0, fmt.Errorf("read transcript %s: %w", s.path, err)
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		complete := err == nil
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, fmt.Errorf("read transcript %s: %w", s.path, err)
		}
		if len(line) > 0 && (complete || json.Valid(bytes.TrimSpace(line))) {
			s.offset += int64(len(line))
			s.entries = append(s.entries, s.parse(line)...)
		}
		if !complete {
			break
		}
	}
	if from < 0 || from > len(s.entries) {
		from = len(s.entries)
	}
	return s.entries[from:], len(s.entries), nil
}

// cleanID refuses an id that could name more than one path element.
func cleanID(id string) error {
	if id == "" || strings.ContainsAny(id, `*?[]\/`) {
		return fmt.Errorf("%q is not a session id", id)
	}
	return nil
}

// newest is the most recently modified of paths, "" for none.
func newest(paths []string) string {
	best, bestTime := "", int64(0)
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && (best == "" || info.ModTime().UnixNano() > bestTime) {
			best, bestTime = p, info.ModTime().UnixNano()
		}
	}
	return best
}

// searchFiles counts, for each file, how many of the excerpt's needles it holds.
// A file that cannot be read costs itself and joins the error; a vanished one is no candidate.
func searchFiles(engine, excerpt string, files []string, sessionOf func(path string) string) ([]Hit, error) {
	needles := ExcerptNeedles(excerpt)
	if len(needles) == 0 {
		return nil, errors.New("the excerpt holds nothing to search for")
	}
	var hits []Hit
	var errs []error
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, &UnreadError{"search", path, err})
			continue
		}
		n := 0
		for _, needle := range needles {
			if bytes.Contains(raw, escaped(needle)) {
				n++
			}
		}
		if n > 0 {
			first, last := span(raw)
			hits = append(hits, Hit{Engine: engine, SessionID: sessionOf(path), Path: path, Hits: n, Needles: len(needles), First: first, Last: last})
		}
	}
	rank(hits)
	return hits, errors.Join(errs...)
}

// timestamp matches a line's own time; one quoted inside a string is escaped and does not.
var timestamp = regexp.MustCompile(`"timestamp":"([^"\\]+)"`)

// span is the earliest and latest time the transcript states.
func span(raw []byte) (first, last time.Time) {
	for _, m := range timestamp.FindAllSubmatch(raw, -1) {
		at, err := time.Parse(time.RFC3339Nano, string(m[1]))
		if err != nil {
			continue
		}
		if first.IsZero() || at.Before(first) {
			first = at
		}
		if at.After(last) {
			last = at
		}
	}
	return first, last
}

// walkFiles lists the regular files under roots whose base name keep accepts.
// A root that does not exist holds nothing; any other walk failure joins the error.
func walkFiles(roots []string, keep func(name string) bool) ([]string, error) {
	var files []string
	var errs []error
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root && errors.Is(err, fs.ErrNotExist) {
					return fs.SkipAll
				}
				errs = append(errs, &UnreadError{"walk", path, err})
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() && keep(d.Name()) {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return files, errors.Join(errs...)
}
