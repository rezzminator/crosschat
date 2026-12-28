package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/transcript"
)

// Starter is an engine that opens a session only with a chat's first prompt:
// until then its message route may refuse the chat, and what is to reach it is
// then typed into its pane.
type Starter interface {
	// Unstarted reports whether c still waits for that prompt.
	Unstarted(c registry.Chat) (bool, error)
	// FirstPrompt types text as that prompt, a *FirstPromptHeld while it cannot.
	FirstPrompt(ctx context.Context, c registry.Chat, text string) error
}

// FirstPromptWaits is why mail for a chat with no prompt yet waits.
const FirstPromptWaits = "this Codex chat has had no prompt yet: it takes messages from its first prompt on"

// FirstPromptHeld is a chat whose first prompt cannot be typed yet; Why says
// more than that, when more is known. It is an ErrInputHeld.
type FirstPromptHeld struct{ Why string }

func (e *FirstPromptHeld) Error() string {
	if e.Why == "" {
		return FirstPromptWaits
	}
	return FirstPromptWaits + " (" + e.Why + ")"
}

func (e *FirstPromptHeld) Is(target error) bool { return target == ErrInputHeld }

// Unstarted reports whether c is a chat whose engine is a Starter and still
// waits for its first prompt.
func Unstarted(c registry.Chat) (bool, error) {
	eng, err := For(c.Engine)
	if err != nil {
		return false, err
	}
	s, ok := eng.(Starter)
	if !ok {
		return false, nil
	}
	return s.Unstarted(c)
}

// Unstarted is a chat with no prompt known and no rollout: Codex writes one
// with the first prompt, and `codex queue` refuses a thread that has none.
func (Codex) Unstarted(c registry.Chat) (bool, error) {
	if !c.Unprompted() {
		return false, nil
	}
	if c.Pending() {
		return true, nil
	}
	if c.TranscriptPath != "" {
		if _, err := os.Stat(c.TranscriptPath); !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	home := c.Home
	if home == "" {
		home = Codex{}.Home()
	}
	r, err := transcript.For("codex")
	if err != nil {
		return false, err
	}
	_, err = r.Locate(home, c.SessionID)
	if errors.Is(err, transcript.ErrNotFound) {
		return true, nil
	}
	return false, err
}

// FirstPrompt types text into c's pane once its input is free.
func (Codex) FirstPrompt(ctx context.Context, c registry.Chat, text string) error {
	if c.State != registry.StateIdle || c.Terminal == "" {
		return &FirstPromptHeld{}
	}
	ref := terminal.Ref(c.Terminal)
	backend, err := registry.TerminalFor(ref, proc.Process{PID: c.HostPID, Start: c.HostStart})
	if err != nil {
		return &FirstPromptHeld{Why: err.Error()}
	}
	err = TypeInput(ctx, Codex{}, backend, ref, text)
	if errors.Is(err, ErrInputHeld) {
		return &FirstPromptHeld{}
	}
	if err != nil {
		return fmt.Errorf("codex wake of chat %s: %w", c.ChatID, err)
	}
	return nil
}
