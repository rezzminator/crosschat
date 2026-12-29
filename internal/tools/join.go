package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/waker"
)

// Waits of the join worker; tests shorten them.
var (
	joinPoll = 2 * time.Second
	loadWait = 30 * time.Second
	// joinAfter is how old an engine process must be before one with no adapter
	// counts as never having loaded crosschat: a fresh one is still loading it.
	joinAfter = 30 * time.Second
	// heldGrace is how long an ask watches a first prompt that cannot be typed
	// yet before it says so: a suggestion in the input takes two looks.
	heldGrace = 5 * time.Second
)

// loadCommand makes a running Claude Code session load the plugins installed
// since it started: their hooks and MCP servers, without a restart.
const loadCommand = "/reload-plugins"

// joinRow is one chat of join's result.
type joinRow struct {
	Address string `json:"address"`
	ChatID  string `json:"chat_id"`
	Outcome string `json:"outcome"` // joined | joining | restarting | failed
	Reason  string `json:"reason,omitempty"`
}

// join is `join`: makes a chat that was open before crosschat was installed
// load it, so messages reach it. Claude Code loads it in the running session;
// the other engines only at a start, so their chats restart in place, resuming
// the session, once their turn ends.
func join(ctx context.Context, reg *registry.Registry, _ *registry.Chat, args json.RawMessage) (Result, error) {
	var a struct {
		Chat string `json:"chat"`
		All  bool   `json:"all"`
	}
	if err := decode("join", args, &a); err != nil {
		return Result{}, err
	}
	if (a.Chat == "") == !a.All {
		return Result{}, errors.New("join: give chat or all, one of them")
	}
	var chats []registry.Chat
	if a.All {
		if err := reg.Reap(ctx); err != nil {
			return Result{}, err
		}
		if _, err := adopt.Scan(ctx, reg); err != nil {
			return Result{}, fmt.Errorf("join: not every running chat could be read: %w", err)
		}
		running, err := reg.Running(ctx)
		if err != nil {
			return Result{}, err
		}
		for _, c := range running {
			unjoined, err := reg.Unjoined(ctx, c)
			if err != nil {
				return Result{}, err
			}
			if unjoined {
				chats = append(chats, c)
			}
		}
	} else {
		c, err := address.Resolve(ctx, reg, a.Chat)
		if err != nil {
			return Result{}, err
		}
		if !c.Running() {
			return Result{}, fmt.Errorf("join: chat %s: %w", c.ChatID, ErrNotRunning)
		}
		chats = []registry.Chat{c}
	}
	rows, lines, failed := []joinRow{}, []string{}, error(nil)
	for _, c := range chats {
		addr, err := address.Of(ctx, reg, c)
		if err != nil {
			return Result{}, err
		}
		row := joinRow{Address: addr, ChatID: c.ChatID}
		if row.Outcome, err = joinOne(ctx, reg, c); err != nil {
			row.Outcome, row.Reason = "failed", err.Error()
			failed = errors.Join(failed, err)
		}
		line := fmt.Sprintf("%q (%s): %s", addr, c.ChatID, map[string]string{
			"joined":     "crosschat reaches it already",
			"joining":    "loads crosschat once it is idle and its input is empty",
			"restarting": "restarts in place once its turn ends",
			"failed":     "not joined: " + row.Reason,
		}[row.Outcome])
		rows, lines = append(rows, row), append(lines, line)
	}
	if len(rows) == 0 {
		return Result{Text: "crosschat reaches every running chat", Data: map[string]any{"chats": rows}}, nil
	}
	text := strings.Join(lines, "\n")
	if failed != nil {
		return Result{Data: map[string]any{"chats": rows}}, &PartialError{Text: text, Err: fmt.Errorf("join: %w", failed)}
	}
	return Result{Text: text, Data: map[string]any{"chats": rows}}, nil
}

func joinOne(ctx context.Context, reg *registry.Registry, c registry.Chat) (string, error) {
	if unjoined, err := reg.Unjoined(ctx, c); err != nil || !unjoined {
		return "joined", err
	}
	if _, _, err := paneOf(c); err != nil {
		return "", err
	}
	if c.Engine == "claude" {
		return "joining", startWorker(ctx, "join", "--chat", c.ChatID)
	}
	_, waits, err := liveReload(ctx, reg, c.ChatID)
	if err != nil || waits { // a restart already waiting brings crosschat in too
		return "restarting", err
	}
	at := time.Now().UnixMilli()
	if _, err := reg.SetReload(ctx, c.ChatID, registry.ReloadOrder{At: at}); err != nil {
		return "", err
	}
	if err := startWorker(ctx, "reload", "--chat", c.ChatID, "--ordered"); err != nil {
		_, restoreErr := reg.RestoreReload(context.WithoutCancel(ctx), c.ChatID, at, nil)
		return "", errors.Join(err, restoreErr)
	}
	return "restarting", nil
}

// WorkJoin is `work join`, started for a chat with mail and no crosschat in
// it: loads crosschat into a Claude Code chat; for one that only a restart
// brings in, and for one it cannot reach, it writes on the waiting mail what
// to do. One runs per chat; a second exits at once.
func WorkJoin(ctx context.Context, reg *registry.Registry, chatID string) error {
	pid := os.Getpid()
	start, err := proc.Start(pid)
	if err != nil {
		return fmt.Errorf("work join: %w", err)
	}
	won, err := reg.ClaimRunner(ctx, chatID, pid, start)
	if err != nil || !won {
		return err
	}
	why, err := load(ctx, reg, chatID)
	if why != "" {
		err = errors.Join(err, reg.NotePending(ctx, chatID, why))
	}
	return errors.Join(err, reg.ReleaseRunner(context.WithoutCancel(ctx), chatID, pid))
}

// load waits until chatID takes the load command, types it and waits for the
// adapter; it returns why the chat is still not joined, "" when it is or when
// it ended or is about to.
func load(ctx context.Context, reg *registry.Registry, chatID string) (string, error) {
	began := time.Now()
	for deadline := began.Add(finishLimit); ; {
		if _, err := adopt.Scan(ctx, reg); err != nil { // another process's fault is no reason to leave this chat
			jsonlog.Error("join", "scan", "chat", chatID, "error", err.Error())
		}
		c, err := reg.Get(ctx, chatID)
		if err != nil || !c.Running() || c.KillAt != 0 {
			return "", err
		}
		if c.Unfound() {
			why := (&engine.FirstPromptHeld{Why: "its process has not been found"}).Error()
			if time.Since(began) >= joinAfter {
				return why, nil
			}
			if err := errors.Join(reg.NotePending(ctx, chatID, why), sleep(ctx, joinPoll)); err != nil {
				return "", err
			}
			continue
		}
		if unjoined, err := reg.Unjoined(ctx, c); err != nil || !unjoined {
			return "", err
		}
		unstarted, err := engine.Unstarted(c)
		if err != nil {
			return "", err
		}
		if unstarted {
			done, err := typeFirst(ctx, reg, c)
			if err != nil || done || !time.Now().Before(deadline) {
				return "", err
			}
			if err := sleep(ctx, joinPoll); err != nil {
				return "", err
			}
			continue
		}
		if young, err := isYoung(c); err != nil {
			return "", err
		} else if young {
			if err := sleep(ctx, joinPoll); err != nil {
				return "", err
			}
			continue
		}
		if c.Engine != "claude" {
			return needsRestart(chatID), nil
		}
		b, ref, err := paneOf(c)
		if err != nil {
			return fmt.Sprintf("this chat was open before crosschat was installed; type %s in it (%v)", loadCommand, err), nil
		}
		if c.State == registry.StateIdle {
			eng, err := engine.For(c.Engine)
			if err != nil {
				return "", err
			}
			free, err := engine.InputFree(ctx, eng, b, ref)
			if err != nil {
				return "its terminal: " + err.Error(), nil
			}
			if free {
				// A turn may have begun during the look at its input.
				now, err := reg.Get(ctx, chatID)
				if err != nil {
					return "", err
				}
				if now.State != registry.StateIdle || now.KillAt != 0 {
					continue
				}
				if err := b.Prompt(ctx, ref, loadCommand); err != nil && !errors.Is(err, terminal.ErrUnconfirmed) {
					return "its terminal: " + err.Error(), nil
				}
				return loaded(ctx, reg, c)
			}
			if err := reg.NotePending(ctx, chatID, loadsWhenFree); err != nil {
				return "", err
			}
		}
		if !time.Now().Before(deadline) {
			return "its input was never empty while it was idle", nil
		}
		if err := sleep(ctx, joinPoll); err != nil {
			return "", err
		}
	}
}

// typeFirst delivers c's waiting mail as its adapter would, had it one, which
// starts its first turn. done is false while the chat may still wait for it: it
// could not be typed (the mail says why), or it was a command, which starts no turn.
func typeFirst(ctx context.Context, reg *registry.Registry, c registry.Chat) (done bool, err error) {
	eng := engine.Codex{}
	var typed error
	commanded := false
	command := waker.Command(eng, waker.PerformOf(eng))
	err = waker.Deliver(ctx, reg, eng, c, func(ctx context.Context, c registry.Chat, text string) error {
		typed = eng.Wake(ctx, c, text)
		return typed
	}, func(ctx context.Context, c registry.Chat, text string) error {
		commanded = true
		typed = command(ctx, c, text)
		return typed
	}, waker.PerformOf(eng))
	switch {
	case errors.Is(typed, engine.ErrInputHeld):
		return false, err
	case typed != nil && !errors.Is(typed, terminal.ErrUnconfirmed):
		// Released with the error on it: tried again until its attempts are spent.
		jsonlog.Error("join", "first prompt not typed", "chat", c.ChatID, "error", typed.Error())
		return false, nil
	case err != nil:
		return false, fmt.Errorf("type the first prompt of chat %s: %w", c.ChatID, err)
	}
	return !commanded, nil
}

const loadsWhenFree = "this chat was open before crosschat was installed and loads it once it is idle and its input is empty"

func needsRestart(chatID string) string {
	return fmt.Sprintf("this chat was open before crosschat was installed and loads it only at a start: `crosschat join %s` restarts it in place", chatID)
}

// isYoung reports whether c's process may still be loading crosschat.
func isYoung(c registry.Chat) (bool, error) {
	began, err := proc.StartedAt(c.HostStart)
	return err == nil && time.Since(began) < joinAfter, err
}

// unreached says why no message can be delivered to c yet, "" when crosschat
// is loaded in it or may still be loading; stuck is whether no waiting brings it
// in: a restart, which nobody but a person orders, or a first prompt nothing can
// type.
func unreached(ctx context.Context, reg *registry.Registry, c registry.Chat) (why string, stuck bool, err error) {
	unjoined, err := reg.Unjoined(ctx, c)
	if err != nil || !unjoined {
		return "", false, err
	}
	if young, err := isYoung(c); err != nil || young {
		return "", false, err
	}
	if unstarted, err := engine.Unstarted(c); err != nil {
		return "", false, err
	} else if unstarted {
		_, _, paneErr := paneOf(c)
		return engine.FirstPromptWaits, paneErr != nil, nil
	}
	if c.Engine != "claude" {
		return needsRestart(c.ChatID), true, nil
	}
	return loadsWhenFree, false, nil
}

func loaded(ctx context.Context, reg *registry.Registry, c registry.Chat) (string, error) {
	for deadline := time.Now().Add(loadWait); ; {
		unjoined, err := reg.Unjoined(ctx, c)
		if err != nil || !unjoined {
			return "", err
		}
		if !time.Now().Before(deadline) {
			return fmt.Sprintf("%s did not load crosschat: its plugin is not installed and enabled in this chat's Claude Code home", loadCommand), nil
		}
		if err := sleep(ctx, deliveryPoll); err != nil {
			return "", err
		}
	}
}
