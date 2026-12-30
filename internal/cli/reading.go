package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/recovery"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// lookupFailures is how many registry lookups in a row end a stream.
const lookupFailures = 3

// openChat opens the transcript of the chat the address names, or of the file
// the address is.
func openChat(ctx context.Context, reg *registry.Registry, target string) (transcript.Source, error) {
	if strings.HasSuffix(target, ".jsonl") {
		src, _, err := transcript.OpenPath(target)
		return src, err
	}
	chat, err := address.Resolve(ctx, reg, target)
	if err != nil {
		return nil, err
	}
	reader, err := transcript.For(chat.Engine)
	if err != nil {
		return nil, err
	}
	return reader.Open(chat)
}

func runRead(ctx context.Context, e env, c command) int {
	tail := 1
	if v, ok := c.flags["tail"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			fmt.Fprintf(e.stderr, "crosschat read: --tail wants a number from 1, got %q\n", v)
			return exitUsage
		}
		tail = n
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		src, err := openChat(ctx, reg, c.positional[0])
		if err != nil {
			return fail(e, err)
		}
		entries, _, err := src.Entries(0)
		if err != nil {
			return fail(e, err)
		}
		if len(entries) > tail {
			entries = entries[len(entries)-tail:]
		}
		if entries == nil {
			entries = []transcript.Entry{}
		}
		switch {
		case c.has("json"):
			out, err := json.MarshalIndent(entries, "", "  ")
			if err != nil {
				return fail(e, err)
			}
			fmt.Fprintln(e.stdout, string(out))
		case c.has("condensed"):
			for _, en := range entries {
				fmt.Fprintln(e.stdout, transcript.Condensed(en))
			}
		default:
			if text := strings.TrimRight(transcript.Render(entries), "\n"); text != "" {
				fmt.Fprintln(e.stdout, text)
			}
		}
		return 0
	})
}

func runStream(ctx context.Context, e env, c command) int {
	o := transcript.FollowOptions{FromStart: c.has("from-start"), Raw: c.has("raw"), Follow: !c.has("no-follow")}
	if v, ok := c.flags["filter"]; ok {
		re, err := regexp.Compile(v)
		if err != nil {
			fmt.Fprintf(e.stderr, "crosschat stream: --filter: %v\n", err)
			return exitUsage
		}
		o.Filter = re
	}
	if v, ok := c.flags["margin"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			fmt.Fprintf(e.stderr, "crosschat stream: --margin wants a number from 0, got %q\n", v)
			return exitUsage
		}
		o.Margin = n
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		src, err := openChat(ctx, reg, c.positional[0])
		if err != nil {
			return fail(e, err)
		}
		if !strings.HasSuffix(c.positional[0], ".jsonl") && o.Follow {
			chat, err := address.Resolve(ctx, reg, c.positional[0])
			if err != nil {
				return fail(e, err)
			}
			o.Alive = streamAlive(ctx, reg, chat.ChatID)
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = transcript.Follow(ctx, src, o, e.stdout)
		switch {
		case errors.Is(err, transcript.ErrGone):
			fmt.Fprintln(e.stderr, "crosschat: the chat has ended")
			return exitNotRunning
		case err == nil, errors.Is(err, context.Canceled):
			return 0
		}
		return fail(e, err)
	})
}

// streamAlive reports ErrGone once the chat ended, an error after repeated
// failed lookups, nil while it runs.
func streamAlive(ctx context.Context, reg *registry.Registry, chatID string) func() error {
	failures := 0
	return func() error {
		err := reg.Reap(ctx)
		var chat registry.Chat
		if err == nil {
			chat, err = reg.Get(ctx, chatID)
		}
		if err != nil {
			if failures++; failures >= lookupFailures {
				return fmt.Errorf("look up the chat: %w", err)
			}
			return nil
		}
		failures = 0
		if !chat.Running() {
			return transcript.ErrGone
		}
		return nil
	}
}

// excerptLimit bounds find's excerpt file: it is searched, not sent, so it is
// not held to a message's size.
const excerptLimit = 16 << 20

// findHit is one hit of find --json.
type findHit struct {
	Engine    string    `json:"engine"`
	SessionID string    `json:"session_id"`
	Address   string    `json:"address"`
	Path      string    `json:"path"`
	Hits      int       `json:"hits"`
	Needles   int       `json:"needles"`
	First     time.Time `json:"first,omitzero"`
	Last      time.Time `json:"last,omitzero"`
}

// findUnread is one part of a store find could not read.
type findUnread struct {
	Engine string `json:"engine"`
	Path   string `json:"path"`
	Error  string `json:"error"`
}

type findResult struct {
	Hits   []findHit    `json:"hits"`
	Unread []findUnread `json:"unread"`
}

// unreadOf splits a reader's error into what could not be read; an error that
// names no part is the whole store in home.
func unreadOf(engine, home string, err error) []findUnread {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var out []findUnread
		for _, one := range joined.Unwrap() {
			out = append(out, unreadOf(engine, home, one)...)
		}
		return out
	}
	var part *transcript.UnreadError
	if errors.As(err, &part) {
		return []findUnread{{engine, part.Path, part.Err.Error()}}
	}
	return []findUnread{{engine, home, err.Error()}}
}

func runFind(ctx context.Context, e env, c command) int {
	raw, err := readFile(c.positional[0], excerptLimit)
	if err != nil {
		return fail(e, fmt.Errorf("find: %w", err))
	}
	if strings.TrimSpace(string(raw)) == "" {
		fmt.Fprintln(e.stderr, "crosschat find: the excerpt file is empty")
		return exitUsage
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		homes, err := adopt.Homes(ctx, reg)
		if err != nil {
			fmt.Fprintln(e.stderr, "crosschat: the registry could not be read, only the default homes are searched:", err)
		}
		failed := err != nil
		// One folder written two ways is searched once.
		claude := append(homes["claude"], c.multi["also-home"]...)
		homes["claude"] = nil
		for _, home := range claude {
			if home = filepath.Clean(home); !slices.Contains(homes["claude"], home) {
				homes["claude"] = append(homes["claude"], home)
			}
		}
		found := findResult{Hits: []findHit{}, Unread: []findUnread{}}
		if failed {
			found.Unread = append(found.Unread, findUnread{"", "registry", err.Error()})
		}
		for _, name := range transcript.Engines {
			reader, err := transcript.For(name)
			if err != nil {
				return fail(e, err)
			}
			for _, home := range homes[name] {
				hits, err := reader.Find(home, string(raw))
				if err != nil {
					failed = true
					fmt.Fprintf(e.stderr, "crosschat: %s store in %s: %v\n", name, home, err)
					found.Unread = append(found.Unread, unreadOf(name, home, err)...)
				}
				for _, h := range hits {
					found.Hits = append(found.Hits, findHit{h.Engine, h.SessionID, addressOfSession(ctx, reg, h), h.Path, h.Hits, h.Needles, h.First, h.Last})
				}
			}
		}
		if e.data != nil {
			*e.data = found
		}
		if c.has("json") {
			out, err := json.MarshalIndent(found, "", "  ")
			if err != nil {
				return fail(e, err)
			}
			fmt.Fprintln(e.stdout, string(out))
		} else {
			for _, h := range found.Hits {
				fmt.Fprintf(e.stdout, "%s\t%s\t%s\t%s\n", h.Engine, h.SessionID, h.Address, h.Path)
			}
		}
		switch {
		case len(found.Hits) > 0:
			return 0
		case failed:
			fmt.Fprintln(e.stderr, "crosschat: no match found, but not every store could be read")
		default:
			fmt.Fprintln(e.stderr, "crosschat: no match")
		}
		return exitFailed
	})
}

// addressOfSession is the address of the chat the hit's session belongs to, or "-".
func addressOfSession(ctx context.Context, reg *registry.Registry, h transcript.Hit) string {
	chats, err := reg.ByAnySession(ctx, h.SessionID)
	if err != nil || len(chats) == 0 {
		return "-"
	}
	addr, err := address.Of(ctx, reg, chats[0])
	if err != nil {
		return "-"
	}
	return addr
}

func runHistory(ctx context.Context, e env, c command) int {
	if len(c.positional) < 1 || len(c.positional) > 2 {
		fmt.Fprintln(e.stderr, "crosschat history: takes SESSION_ID_PREFIX|TRANSCRIPT_PATH [MESSAGES]")
		return exitUsage
	}
	count := 10
	if len(c.positional) == 2 {
		n, err := strconv.Atoi(c.positional[1])
		if err != nil || n < 1 {
			fmt.Fprintf(e.stderr, "crosschat history: MESSAGES wants a number from 1, got %q\n", c.positional[1])
			return exitUsage
		}
		count = n
	}
	project, scoped := c.flags["project"]
	if scoped && transcript.CleanProject(project) != nil {
		fmt.Fprintf(e.stderr, "crosschat history: --project takes one folder name, got %q\n", project)
		return exitUsage
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		src, path, err := historySource(ctx, reg, c.positional[0], project)
		if err != nil {
			return fail(e, err)
		}
		entries, _, err := src.Entries(0)
		if err != nil {
			return fail(e, err)
		}
		var talk []transcript.Entry
		for _, en := range entries {
			if en.Role == transcript.RoleUser || en.Role == transcript.RoleAssistant {
				talk = append(talk, en)
			}
		}
		if len(talk) > count {
			talk = talk[len(talk)-count:]
		}
		fmt.Fprintln(e.stdout, path)
		for _, en := range talk {
			stamp := "?"
			if !en.At.IsZero() {
				stamp = en.At.Format("2006-01-02 15:04:05")
			}
			fmt.Fprintf(e.stdout, "%s %s: %s\n", stamp, en.Role, transcript.Truncate(strings.Join(strings.Fields(en.Text), " "), 400))
		}
		return 0
	})
}

// historySource finds the transcript a session id prefix or a path names: the
// registry first, then each engine's stores. project, when not "", keeps only
// the Claude Code sessions of that project folder (a path names its own file;
// the other engines are not asked by project). A store that could not be read is
// an error, never "not found".
func historySource(ctx context.Context, reg *registry.Registry, target, project string) (transcript.Source, string, error) {
	if strings.HasSuffix(target, ".jsonl") {
		src, _, err := transcript.OpenPath(target)
		return src, target, err
	}
	chats, err := reg.ByAnySession(ctx, target)
	if err != nil {
		return nil, "", err
	}
	if len(chats) == 0 {
		if chat, rerr := address.Resolve(ctx, reg, target); rerr == nil {
			chats = []registry.Chat{chat}
		}
	}
	if project != "" {
		chats = slices.DeleteFunc(chats, func(c registry.Chat) bool {
			if c.Engine != "claude" {
				return false
			}
			path := c.TranscriptPath
			if path == "" {
				path, _ = transcript.LocateProject(c.Home, project, c.SessionID) // not found: the chat is not of this project
			}
			return filepath.Base(filepath.Dir(path)) != project
		})
	}
	if len(chats) == 0 {
		homes, err := adopt.Homes(ctx, reg)
		if err != nil {
			return nil, "", err
		}
		for _, name := range transcript.Engines {
			for _, home := range homes[name] {
				reader, _ := transcript.For(name)
				found := registry.Chat{Engine: name, SessionID: target, Home: home}
				var err error
				if name == "claude" && project != "" {
					found.TranscriptPath, err = transcript.LocateProject(home, project, target)
				} else {
					_, err = reader.Locate(home, target)
				}
				if err == nil {
					chats = append(chats, found)
					break
				} else if !errors.Is(err, transcript.ErrNotFound) {
					return nil, "", fmt.Errorf("%s store in %s: %w", name, home, err)
				}
			}
			if len(chats) > 0 {
				break
			}
		}
	}
	if len(chats) == 0 {
		return nil, "", &address.ErrNotFound{Address: target}
	}
	chat := chats[0]
	reader, err := transcript.For(chat.Engine)
	if err != nil {
		return nil, "", err
	}
	src, err := reader.Open(chat)
	if err != nil {
		return nil, "", err
	}
	path := chat.TranscriptPath
	if path == "" {
		if path, err = reader.Locate(chat.Home, chat.SessionID); err != nil {
			path = chat.Engine + " session " + chat.SessionID
		}
	}
	return src, filepath.Clean(path), nil
}

func runSave(ctx context.Context, e env, c command) int {
	args := map[string]any{"file": c.positional[0]}
	copyFlags(c, args, "chat", "transcript")
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		// Without a chat or transcript named, save the chat this shell runs inside.
		var caller *registry.Chat
		if !c.has("chat") && !c.has("transcript") {
			var err error
			if caller, err = callerOf(ctx, reg, c, false); err != nil {
				return fail(e, err)
			}
		}
		return printTool(ctx, e, c, reg, caller, "save", args)
	})
}

func runRecover(ctx context.Context, e env, c command) int {
	target := c.positional[0]
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		home := engine.Home("codex")
		chats, err := reg.ByAnySession(ctx, target)
		if err != nil {
			return fail(e, err)
		}
		for _, ch := range chats {
			switch ch.Engine {
			case "claude":
				fmt.Fprintf(e.stderr, "crosschat recover: only Codex rollouts are rebuilt; resume this chat with: claude --resume %s\n", ch.SessionID)
				return exitFailed
			case "opencode":
				fmt.Fprintf(e.stderr, "crosschat recover: only Codex rollouts are rebuilt; resume this chat with: opencode -s %s\n", ch.SessionID)
				return exitFailed
			case "omp":
				fmt.Fprintf(e.stderr, "crosschat recover: only Codex rollouts are rebuilt; resume this chat with: omp --resume %s\n", ch.SessionID)
				return exitFailed
			case "codex":
				if ch.Home != "" {
					home = ch.Home
				}
			}
		}
		res, err := recovery.Run(ctx, home, target)
		if err != nil {
			return fail(e, err)
		}
		fmt.Fprintf(e.stdout, "recovered %s\nrollout: %s\nfolder: %s\nmessages: %d\ncarried through compaction: %d\nmalformed lines: %d\n",
			res.ThreadID, res.Rollout, res.Dir, res.Messages, res.Carried, res.Malformed)
		return 0
	})
}
