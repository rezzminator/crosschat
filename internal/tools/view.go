package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
)

// endedListed is how many ended chats ls with all adds, newest first.
const endedListed = 100

// lastPromptShown is how much of the last prompt status shows.
const lastPromptShown = 500

// lsRow is one chat of ls.
type lsRow struct {
	Address      string `json:"address"`
	ChatID       string `json:"chat_id"`
	SessionID    string `json:"session_id"`
	Engine       string `json:"engine"`
	Name         string `json:"name"`
	State        string `json:"state"`
	Directory    string `json:"directory"`
	LastActivity int64  `json:"last_activity"`
}

func ls(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		All       bool   `json:"all"`
		Engine    string `json:"engine"`
		Directory string `json:"directory"`
	}
	if err := decode("ls", args, &a); err != nil {
		return Result{}, err
	}
	if a.Engine != "" && !slices.Contains(registry.Engines, a.Engine) {
		return Result{}, fmt.Errorf("ls: unknown engine %q (want claude, codex or opencode)", a.Engine)
	}
	if err := reg.Reap(ctx); err != nil {
		return Result{}, err
	}
	chats, err := reg.Running(ctx)
	if err != nil {
		return Result{}, err
	}
	if a.All {
		ended, err := reg.Ended(ctx, endedListed)
		if err != nil {
			return Result{}, err
		}
		chats = append(chats, ended...)
	}
	rows := []lsRow{}
	for _, c := range chats {
		if (a.Engine != "" && c.Engine != a.Engine) || (a.Directory != "" && filepath.Clean(c.Directory) != filepath.Clean(a.Directory)) {
			continue
		}
		addr, err := address.Of(ctx, reg, c)
		if err != nil {
			return Result{}, err
		}
		rows = append(rows, lsRow{addr, c.ChatID, c.SessionID, c.Engine, c.DisplayName(), c.State, c.Directory, c.LastActivity()})
	}
	if len(rows) == 0 {
		return Result{Text: "no chats", Data: map[string]any{"chats": rows}}, nil
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ADDRESS\tENGINE\tSTATE\tFOLDER\tLAST ACTIVITY")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Address, r.Engine, r.State, folder(r.Directory), when(r.LastActivity))
	}
	w.Flush()
	return Result{Text: strings.TrimSuffix(b.String(), "\n"), Data: map[string]any{"chats": rows}}, nil
}

// statusData is status's and whoami's structured result.
type statusData struct {
	Address        string `json:"address"`
	ChatID         string `json:"chat_id"`
	SessionID      string `json:"session_id"`
	Engine         string `json:"engine"`
	Name           string `json:"name"`
	State          string `json:"state"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	Directory      string `json:"directory"`
	TranscriptPath string `json:"transcript_path"`
	PromptCount    int    `json:"prompt_count"`
	LastPrompt     string `json:"last_prompt"`
	LastAnswerAt   int64  `json:"last_answer_at"`
	BornAt         int64  `json:"born_at"`
	EndedAt        int64  `json:"ended_at"`
	EndReason      string `json:"end_reason"`
}

func status(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	c, err := chatArgument(ctx, reg, "status", args)
	if err != nil {
		return Result{}, err
	}
	return statusResult(ctx, reg, c)
}

func whoami(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	if err := decode("whoami", args, &struct{}{}); err != nil {
		return Result{}, err
	}
	if caller == nil {
		return Result{}, errors.New("whoami: the caller is not a chat")
	}
	return statusResult(ctx, reg, *caller)
}

func statusResult(ctx context.Context, reg *registry.Registry, c registry.Chat) (Result, error) {
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	prompt := c.LastPrompt
	if len(prompt) > lastPromptShown {
		prompt = strings.ToValidUTF8(prompt[:lastPromptShown], "")
	}
	d := statusData{addr, c.ChatID, c.SessionID, c.Engine, c.DisplayName(), c.State, c.Model, c.Effort, c.Directory, c.TranscriptPath, c.PromptCount, prompt, c.LastAnswerAt, c.BornAt, c.EndedAt, c.EndReason}
	lines := []string{
		"address: " + d.Address,
		"chat id: " + d.ChatID,
		"session id: " + d.SessionID,
		"engine: " + d.Engine,
		"state: " + d.State,
		"model: " + dash(d.Model),
		"effort: " + dash(d.Effort),
		"directory: " + dash(d.Directory),
		"transcript: " + dash(d.TranscriptPath),
		fmt.Sprintf("prompts: %d", d.PromptCount),
		"last prompt: " + dash(d.LastPrompt),
		"last answer: " + when(d.LastAnswerAt),
		"born: " + when(d.BornAt),
	}
	if d.EndedAt != 0 {
		lines = append(lines, "ended: "+when(d.EndedAt)+" ("+dash(d.EndReason)+")")
	}
	return Result{Text: strings.Join(lines, "\n"), Data: d}, nil
}

func last(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	c, err := chatArgument(ctx, reg, "last", args)
	if err != nil {
		return Result{}, err
	}
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	data := map[string]any{"address": addr, "answer": c.LastAnswer, "answered_at": c.LastAnswerAt}
	if c.LastAnswerAt == 0 {
		return Result{Text: fmt.Sprintf("%q has no answer recorded yet", addr), Data: data}, nil
	}
	return Result{Text: fmt.Sprintf("last answer of %q at %s:\n\n%s", addr, when(c.LastAnswerAt), c.LastAnswer), Data: data}, nil
}

func name(ctx context.Context, reg *registry.Registry, caller *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Name string `json:"name"`
		Chat string `json:"chat"`
	}
	if err := decode("name", args, &a); err != nil {
		return Result{}, err
	}
	newName := registry.CleanName(a.Name)
	if newName == "" || strings.Contains(newName, "#") || newName != strings.TrimSpace(a.Name) {
		return Result{}, fmt.Errorf("name: %q is not a name (no '#', ':' or line breaks, not empty)", a.Name)
	}
	var c registry.Chat
	switch {
	case a.Chat != "":
		var err error
		if c, err = address.Resolve(ctx, reg, a.Chat); err != nil {
			return Result{}, err
		}
	case caller != nil:
		c = *caller
	default:
		return Result{}, errors.New("name: the caller is not a chat; name one with chat")
	}
	c, err := reg.Record(ctx, registry.Event{Kind: registry.Refresh, Engine: c.Engine, SessionID: c.SessionID, Name: newName, NameSource: "user"})
	if err != nil {
		return Result{}, err
	}
	addr, err := address.Of(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: fmt.Sprintf("named %q; address %q", newName, addr), Data: map[string]any{"address": addr, "name": newName, "chat_id": c.ChatID}}, nil
}

// chatArgument resolves the required chat argument of tool.
func chatArgument(ctx context.Context, reg *registry.Registry, tool string, args json.RawMessage) (registry.Chat, error) {
	var a struct {
		Chat string `json:"chat"`
	}
	if err := decode(tool, args, &a); err != nil {
		return registry.Chat{}, err
	}
	if a.Chat == "" {
		return registry.Chat{}, fmt.Errorf("%s: chat is required", tool)
	}
	return address.Resolve(ctx, reg, a.Chat)
}

// when formats a time in milliseconds for a person: local time, "-" for none.
func when(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05")
}

func folder(dir string) string {
	if dir == "" {
		return "-"
	}
	return filepath.Base(dir)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
