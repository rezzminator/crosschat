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
	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/oneshot"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// endedListed is how many ended, and how many killed, chats ls adds unless uncapped, newest first.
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
	Model        string `json:"model"`
	Home         string `json:"home"`
	Hosting      string `json:"hosting"`
	Terminal     string `json:"terminal"`
	WaitingFor   string `json:"waiting_for"`
	LastPrompt   string `json:"last_prompt"` // its first lastPromptShown bytes
	KilledAt     int64  `json:"killed_at"`
	EndReason    string `json:"end_reason"`
	Unnamed      bool   `json:"unnamed,omitempty"` // Name is made up from the folder and the chat id
	Origin       string `json:"origin"`            // created: crosschat started it; else the person did
}

func ls(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		All       bool   `json:"all"`
		Killed    bool   `json:"killed"`
		Uncapped  bool   `json:"uncapped"`
		Engine    string `json:"engine"`
		Directory string `json:"directory"`
		// Session, given, keeps the chats whose current session id is one of these.
		Session []string `json:"session"`
	}
	if err := decode("ls", args, &a); err != nil {
		return Result{}, err
	}
	if a.Engine != "" && !slices.Contains(registry.Engines, a.Engine) {
		return Result{}, fmt.Errorf("ls: unknown engine %q (want claude, codex, opencode or omp)", a.Engine)
	}
	if err := FireDue(ctx, reg); err != nil {
		return Result{}, err
	}
	if err := reg.Reap(ctx); err != nil {
		return Result{}, err
	}
	if _, err := adopt.Scan(ctx, reg); err != nil {
		jsonlog.Error("tools", "ls may miss a chat: not every running engine process could be read", "error", err.Error())
	}
	var chats []registry.Chat
	leftOut := 0
	for _, part := range []struct {
		asked, capped bool
		list          func() ([]registry.Chat, error)
	}{
		{a.All || !a.Killed, false, func() ([]registry.Chat, error) { return reg.Running(ctx, a.Session...) }},
		{a.All, !a.Uncapped, func() ([]registry.Chat, error) { return reg.Hidden(ctx, false, a.Session...) }},
		{a.Killed, !a.Uncapped, func() ([]registry.Chat, error) { return reg.Hidden(ctx, true, a.Session...) }},
	} {
		if !part.asked {
			continue
		}
		some, err := part.list()
		if err != nil {
			return Result{}, err
		}
		// Filtered before the cap, so what is left out is of what was asked for.
		some = slices.DeleteFunc(some, func(c registry.Chat) bool {
			return (a.Engine != "" && c.Engine != a.Engine) || (a.Directory != "" && filepath.Clean(c.Directory) != filepath.Clean(a.Directory))
		})
		if part.capped && len(some) > endedListed {
			leftOut += len(some) - endedListed
			some = some[:endedListed]
		}
		chats = append(chats, some...)
	}
	killed, err := reg.KilledCount(ctx)
	if err != nil {
		return Result{}, err
	}
	rows := []lsRow{}
	for _, c := range chats {
		addr, err := address.Of(ctx, reg, c)
		if err != nil {
			return Result{}, err
		}
		rows = append(rows, lsRow{addr, c.ChatID, c.SessionID, c.Engine, c.DisplayName(), c.State, c.Directory, c.LastActivity(), c.Model, c.Home, c.Hosting, c.Terminal, c.WaitingFor, head(c.LastPrompt), c.KilledAt, c.EndReason, c.Name == "", c.Origin})
	}
	if len(rows) == 0 {
		return Result{Text: "no chats", Data: map[string]any{"chats": rows, "killed_count": killed}}, nil
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ADDRESS\tENGINE\tSTATE\tFOLDER\tLAST ACTIVITY")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Address, r.Engine, r.State, folder(r.Directory), when(r.LastActivity))
	}
	w.Flush()
	data := map[string]any{"chats": rows, "killed_count": killed}
	if leftOut > 0 {
		data["left_out"] = leftOut
		fmt.Fprintf(&b, "%d older ended chats are left out; --uncapped lists them\n", leftOut)
	}
	return Result{Text: strings.TrimSuffix(b.String(), "\n"), Data: data}, nil
}

// statusData is status's and whoami's structured result.
type statusData struct {
	Address        string `json:"address"`
	ChatID         string `json:"chat_id"`
	SessionID      string `json:"session_id"`
	Engine         string `json:"engine"`
	Name           string `json:"name"`
	Unnamed        bool   `json:"unnamed,omitempty"` // name is made up from the folder and the chat id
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
	Hosting        string `json:"hosting"`
	Terminal       string `json:"terminal"`
	WaitingFor     string `json:"waiting_for"`
	LastError      string `json:"last_error"`
	LastErrorAt    int64  `json:"last_error_at"`
	KillAt         int64  `json:"kill_at"`
	Summary        string `json:"summary,omitempty"`
	Ask            string `json:"ask,omitempty"`
	SummaryCached  bool   `json:"summary_cached,omitempty"`

	KilledAt      int64  `json:"killed_at"`
	Origin        string `json:"origin"` // created: crosschat started it; else the person did
	Home          string `json:"home"`
	LastEntry     string `json:"last_entry"`      // the newest transcript entry on one line: U prompt, A answer, T tool|input
	LastAnswer    string `json:"last_answer"`     // its first lastPromptShown bytes; last gives it whole
	IdleSeconds   int64  `json:"idle_seconds"`    // since the last turn ended, 0 while one runs
	TurnStartedAt int64  `json:"turn_started_at"` // 0 while idle
	// What the last request filled of the context window, 0 where the engine's
	// transcript does not state it; ContextError says why it could not be read.
	ContextTokens int64  `json:"context_tokens"`
	ContextWindow int64  `json:"context_window"`
	ContextPct    int64  `json:"context_pct"`
	ContextError  string `json:"context_error,omitempty"`
}

func status(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat    string `json:"chat"`
		Summary bool   `json:"summary"`
		Ask     bool   `json:"ask"`
		Engine  string `json:"engine"`
		Model   string `json:"model"`
	}
	if err := decode("status", args, &a); err != nil {
		return Result{}, err
	}
	if a.Chat == "" {
		return Result{}, errors.New("status: chat is required")
	}
	c, err := address.Resolve(ctx, reg, a.Chat)
	if err != nil {
		return Result{}, err
	}
	res, err := statusResult(ctx, reg, c)
	if err != nil {
		return Result{}, err
	}
	if a.Engine == "" {
		a.Engine = oneshot.DefaultEngine
	}
	if a.Model == "" && a.Engine == oneshot.DefaultEngine {
		a.Model = oneshot.DefaultModel
	}
	d := res.Data.(statusData)
	if a.Summary {
		prompt, said, err := summaryPrompt(c)
		if err != nil {
			return Result{}, fmt.Errorf("status: summary: %w", err)
		}
		// The kept summary stands until the transcript grows or another writer is asked for.
		key := fmt.Sprintf("%s %d %s %s", c.SessionID, said, a.Engine, a.Model)
		if d.Summary, d.SummaryCached, err = reg.Summary(ctx, c.ChatID, key); err != nil {
			return Result{}, fmt.Errorf("status: summary: %w", err)
		}
		if !d.SummaryCached {
			if d.Summary, err = oneshot.Run(ctx, a.Engine, a.Model, prompt); err != nil {
				return Result{}, fmt.Errorf("status: summary: %w", err)
			}
			if err := reg.SetSummary(ctx, c.ChatID, key, d.Summary); err != nil {
				return Result{}, fmt.Errorf("status: summary: %w", err)
			}
		}
		res.Text += "\nsummary: " + d.Summary
	}
	if a.Ask {
		b, ref, err := paneOf(c)
		if err != nil {
			return Result{}, fmt.Errorf("status: ask: %w", err)
		}
		screen, err := b.Capture(ctx, ref, 0)
		if err != nil {
			return Result{}, fmt.Errorf("status: ask: %w", err)
		}
		if d.Ask, err = oneshot.Run(ctx, a.Engine, a.Model, askPrompt+"\n\nLast prompt: "+c.LastPrompt+"\n\nLive pane capture:\n"+screen); err != nil {
			return Result{}, fmt.Errorf("status: ask: %w", err)
		}
		res.Text += "\nask: " + d.Ask
	}
	res.Data = d
	return res, nil
}

// Prompts of status --summary and --ask.
const (
	summaryInstruction = "Summarize this exchange in <= 40 words: what was asked, what was delivered or is still in flight."
	askPrompt          = "State this chat's CURRENT status in <= 40 words: what it is doing right now, and whether it is working, waiting on input, blocked, finished, or errored. Ground the answer in the live pane capture; use the last human exchange only as background context."
	summaryEntries     = 20
)

// summaryPrompt is the instruction, the chat's last prompt and answer and its
// last summaryEntries transcript entries; said is how far the transcript
// reaches.
func summaryPrompt(c registry.Chat) (prompt string, said int, err error) {
	reader, err := transcript.For(c.Engine)
	if err != nil {
		return "", 0, err
	}
	src, err := reader.Open(c)
	if err != nil {
		return "", 0, err
	}
	entries, said, err := src.Entries(0)
	if err != nil {
		return "", 0, err
	}
	if len(entries) > summaryEntries {
		entries = entries[len(entries)-summaryEntries:]
	}
	return summaryInstruction + "\n\nLast prompt: " + c.LastPrompt + "\n\nLast answer: " + c.LastAnswer + "\n\nLast entries:\n" + transcript.Render(entries), said, nil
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
	d := statusData{Address: addr, ChatID: c.ChatID, SessionID: c.SessionID, Engine: c.Engine, Name: c.DisplayName(), Unnamed: c.Name == "", State: c.State, Model: c.Model, Effort: c.Effort,
		Directory: c.Directory, TranscriptPath: c.TranscriptPath, PromptCount: c.PromptCount, LastPrompt: head(c.LastPrompt), LastAnswerAt: c.LastAnswerAt, BornAt: c.BornAt,
		EndedAt: c.EndedAt, EndReason: c.EndReason, Hosting: c.Hosting, Terminal: c.Terminal, WaitingFor: c.WaitingFor, LastError: c.LastError, LastErrorAt: c.LastErrorAt,
		KillAt: c.KillAt, KilledAt: c.KilledAt, Origin: c.Origin, Home: c.Home, LastAnswer: head(c.LastAnswer)}
	switch c.State {
	case registry.StateIdle:
		d.IdleSeconds = max(0, time.Now().UnixMilli()-max(c.BornAt, c.LastAnswerAt, c.LastErrorAt)) / 1000
	case registry.StateBusy, registry.StateWaiting:
		d.TurnStartedAt = c.LastPromptAt
	}
	if !c.Pending() {
		f, err := transcript.FactsOf(c)
		switch {
		case err == nil:
			d.ContextTokens, d.ContextWindow, d.LastEntry = f.ContextTokens, f.ContextWindow, transcript.Condensed(f.Newest)
			if d.Model == "" { // the engine's hooks name it only once a turn ends
				d.Model = f.Model
			}
			if f.ContextWindow > 0 {
				d.ContextPct = f.ContextTokens * 100 / f.ContextWindow
			}
		case !errors.Is(err, transcript.ErrNotFound):
			d.ContextError = err.Error()
		}
	}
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
		"hosting: " + dash(d.Hosting),
		"terminal: " + dash(d.Terminal),
	}
	switch {
	case d.ContextError != "":
		lines = append(lines, "context: unreadable: "+d.ContextError)
	case d.ContextWindow > 0:
		lines = append(lines, fmt.Sprintf("context: %d of %d tokens (%d%%)", d.ContextTokens, d.ContextWindow, d.ContextPct))
	case d.ContextTokens > 0:
		lines = append(lines, fmt.Sprintf("context: %d tokens", d.ContextTokens))
	}
	if d.WaitingFor != "" {
		lines = append(lines, "waiting for: "+d.WaitingFor)
	}
	if d.LastErrorAt != 0 {
		lines = append(lines, "last error: "+when(d.LastErrorAt)+": "+d.LastError)
	}
	if d.KillAt != 0 {
		lines = append(lines, "kill pending since: "+when(d.KillAt))
	}
	if d.EndedAt != 0 {
		lines = append(lines, "ended: "+when(d.EndedAt)+" ("+dash(d.EndReason)+")")
	}
	return Result{Text: strings.Join(lines, "\n"), Data: d}, nil
}

// head is the first lastPromptShown bytes of a prompt or answer, cut on a
// character boundary.
func head(text string) string {
	if len(text) <= lastPromptShown {
		return text
	}
	return strings.ToValidUTF8(text[:lastPromptShown], "")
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
	data := map[string]any{"address": addr, "engine": c.Engine, "state": c.State, "answer": c.LastAnswer, "answered_at": c.LastAnswerAt}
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
	if newName == "" || address.IsSelf(newName) || strings.Contains(newName, "#") || newName != strings.TrimSpace(a.Name) {
		return Result{}, fmt.Errorf("name: %q is not a name (no '#', ':' or line breaks, not empty, not self or me)", a.Name)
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
	// The window first: a program that decorates window titles redraws at the engine's own change of title.
	window, windowErr := titleWindow(ctx, c, newName)
	pushed, err := pushName(ctx, c, newName)
	if err != nil {
		return Result{}, err
	}
	if windowErr != nil {
		return Result{}, fmt.Errorf("name: the registry holds the name; the window's title: %w", windowErr)
	}
	pushed += window
	return Result{Text: fmt.Sprintf("named %q; address %q; %s", newName, addr, pushed), Data: map[string]any{"address": addr, "name": newName, "chat_id": c.ChatID, "engine_title": pushed}}, nil
}

// titleWindow titles a running chat's own window with its name and says what
// happened; a chat in no window crosschat drives has none to title.
func titleWindow(ctx context.Context, c registry.Chat, title string) (string, error) {
	if !c.Running() || c.Hosting != registry.HostingPane || c.Terminal == "" {
		return "", nil
	}
	b, ref, err := paneOf(c)
	if err == nil {
		err = b.Rename(ctx, ref, title)
	}
	switch {
	case errors.Is(err, terminal.ErrSharedWindow):
		return "; its window holds other panes and keeps its title", nil
	case errors.Is(err, terminal.ErrNoTerminal):
		return "", nil
	case err != nil:
		return "", err
	}
	return "; its window is titled too", nil
}

// pushName writes the name into the engine's own title through its
// Renamer and says which happened; the registry name is the address either
// way.
func pushName(ctx context.Context, c registry.Chat, newName string) (string, error) {
	eng, err := engine.For(c.Engine)
	if err != nil {
		return "", err
	}
	rn, ok := eng.(engine.Renamer)
	if !ok {
		return "the engine's own title is unchanged (it has no rename route)", nil
	}
	err = rn.Rename(ctx, c, newName)
	var noRoute *engine.ErrNoRoute
	if errors.As(err, &noRoute) {
		return "the engine's own title is unchanged (" + noRoute.Why + ")", nil
	}
	if err != nil {
		return "", fmt.Errorf("name: the registry holds the name; the engine's title: %w", err)
	}
	return "the engine's own title is set too", nil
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
