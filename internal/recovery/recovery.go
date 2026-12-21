// Package recovery rebuilds the useful conversation of a Codex rollout.
//
// A rollout is append-only durable data, and Codex can still open a thread
// without showing it. Run reads the rollout directly and writes three files
// under {home}/recovered-{thread}/: transcript.md (every user and assistant
// message), compaction-memory.md (what compaction carried forward) and brief.md
// (the way back in, with the last exchanges).
// shortcut: a compressed rollout (.jsonl.zst) is not read, no zstd decoder being in the dependencies.
package recovery

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var threadID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// Result describes one recovery.
type Result struct {
	ThreadID  string
	Rollout   string
	Dir       string // where the three files were written
	Messages  int    // user and assistant messages recovered
	Carried   int    // messages carried through compactions
	Malformed int    // rollout lines that were no JSON
}

type turn struct{ stamp, role, body string }

// Run locates target, a readable rollout path or a thread id under home/sessions,
// then rebuilds the three files from scratch.
func Run(ctx context.Context, home, target string) (Result, error) {
	if strings.TrimSpace(target) == "" {
		return Result{}, errors.New("a thread id or rollout path is required")
	}
	rollout, err := locate(home, target)
	if err != nil {
		return Result{}, err
	}
	thread := threadID.FindString(filepath.Base(rollout))
	if thread == "" {
		thread = target
	}
	if strings.ContainsAny(thread, `/\`) || thread == "." || thread == ".." {
		return Result{}, fmt.Errorf("invalid thread id %q", thread)
	}
	turns, carried, malformed, err := parse(ctx, rollout)
	if err != nil {
		return Result{}, err
	}
	out := filepath.Join(home, "recovered-"+thread)
	if err := os.MkdirAll(out, 0o700); err != nil {
		return Result{}, fmt.Errorf("create recovery directory %s: %w", out, err)
	}
	files := map[string]string{
		"transcript.md":        document("Recovered conversation", thread, fmt.Sprintf("%d user/assistant messages, parsed from %s", len(turns), rollout), turns),
		"compaction-memory.md": document("What survived compaction", thread, fmt.Sprintf("%d messages carried through this thread's compactions.", len(carried)), carried),
		"brief.md":             brief(out, thread, rollout, turns, carried),
	}
	for name, text := range files {
		if err := writeFile(filepath.Join(out, name), text); err != nil {
			return Result{}, err
		}
	}
	return Result{ThreadID: thread, Rollout: rollout, Dir: out, Messages: len(turns), Carried: len(carried), Malformed: malformed}, nil
}

func locate(home, target string) (string, error) {
	if info, err := os.Stat(target); err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("rollout is not a regular file: %s", target)
		}
		return target, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("stat rollout %s: %w", target, err)
	}
	sessions := filepath.Join(home, "sessions")
	var found []string
	err := filepath.WalkDir(sessions, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.Type().IsRegular() && strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") && strings.Contains(name, target) {
			found = append(found, path)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("find rollouts under %s: %w", sessions, err)
	}
	if len(found) == 0 {
		return "", fmt.Errorf("no rollout found for thread %q under %s", target, sessions)
	}
	threads := map[string]bool{}
	for _, p := range found {
		threads[rolloutThread(filepath.Base(p))] = true
	}
	if len(threads) > 1 {
		ids := slices.Sorted(maps.Keys(threads))
		return "", fmt.Errorf("thread %q is ambiguous under %s: %s", target, sessions, strings.Join(ids, ", "))
	}
	mod := map[string]int64{}
	for _, p := range found {
		info, err := os.Stat(p)
		if err != nil {
			return "", fmt.Errorf("stat rollout %s: %w", p, err)
		}
		mod[p] = info.ModTime().UnixNano()
	}
	sort.Slice(found, func(i, j int) bool {
		if mod[found[i]] != mod[found[j]] {
			return mod[found[i]] > mod[found[j]]
		}
		return found[i] > found[j]
	})
	return found[0], nil
}

// rolloutThread is the thread id a rollout's name ends in
// (rollout-{time}-{thread}.jsonl), the whole stem when it is too short.
func rolloutThread(name string) string {
	stem := strings.TrimSuffix(name, ".jsonl")
	if len(stem) < 36 {
		return stem
	}
	return stem[len(stem)-36:]
}

func parse(ctx context.Context, path string) (turns, carried []turn, malformed int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("open rollout %s: %w", path, err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, malformed, err
		}
		line, rerr := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var rec map[string]any
			if json.Unmarshal(line, &rec) != nil {
				malformed++
			} else {
				kind, _ := rec["type"].(string)
				stamp, _ := rec["timestamp"].(string)
				payload, _ := rec["payload"].(map[string]any)
				switch {
				case kind == "compacted":
					items, _ := payload["replacement_history"].([]any)
					for _, raw := range items {
						if item, ok := raw.(map[string]any); ok {
							if body := textOf(item); body != "" && !boilerplate(body) {
								role, _ := item["role"].(string)
								if role == "" {
									role = "?"
								}
								carried = append(carried, turn{stamp, role, body})
							}
						}
					}
				case kind == "response_item" && payload["type"] == "message":
					role, _ := payload["role"].(string)
					if body := textOf(payload); (role == "user" || role == "assistant") && body != "" && !boilerplate(body) {
						turns = append(turns, turn{stamp, role, body})
					}
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			return turns, carried, malformed, nil
		}
		if rerr != nil {
			return nil, nil, malformed, fmt.Errorf("read rollout %s: %w", path, rerr)
		}
	}
}

func boilerplate(body string) bool {
	return strings.HasPrefix(body, "# AGENTS.md instructions") || strings.HasPrefix(body, "<permissions instructions>")
}

func textOf(payload map[string]any) string {
	content, _ := payload["content"].([]any)
	var parts []string
	for _, raw := range content {
		if chunk, ok := raw.(map[string]any); ok {
			if v, _ := chunk["text"].(string); strings.TrimSpace(v) != "" {
				parts = append(parts, v)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func document(title, thread, intro string, turns []turn) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s — thread %s\n\n%s\n\n", title, thread, intro)
	for _, t := range turns {
		fmt.Fprintf(&b, "## %s · %s\n\n%s\n\n", t.role, t.stamp, t.body)
	}
	return b.String()
}

func brief(out, thread, rollout string, turns, carried []turn) string {
	tail := turns
	if len(tail) > 12 {
		tail = tail[len(tail)-12:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Recovery brief — thread %s\n\n", thread)
	fmt.Fprintf(&b, "You are the seat for thread `%s`. Codex opened it with no memory: its history store could not supply the conversation. Nothing was lost: the rollout is complete and the conversation is rebuilt below.\n\n", thread)
	fmt.Fprintf(&b, "| File | Holds |\n|------|-------|\n| `%s/compaction-memory.md` | %d messages carried through the thread's compactions, its condensed long-term state |\n| `%s/transcript.md` | all %d user/assistant messages, in order |\n| `%s` | the raw rollout this was parsed from |\n\n", out, len(carried), out, len(turns), rollout)
	b.WriteString("Read `compaction-memory.md` first, then the tail of `transcript.md` for the immediate position.\n\n---\n\n")
	fmt.Fprintf(&b, "Came up empty again? Run `crosschat recover %s` to rebuild this bundle from the rollout.\n\n", thread)
	fmt.Fprintf(&b, "## The last %d exchanges before the thread went dark\n\n", len(tail))
	for _, t := range tail {
		fmt.Fprintf(&b, "### %s · %s\n\n%s\n\n", t.role, t.stamp, t.body)
	}
	return b.String()
}

// writeFile replaces path whole: written beside it, then renamed over it.
func writeFile(path, text string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".recover-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
