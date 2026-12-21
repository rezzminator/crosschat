package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// Launcher builds the engine's own command lines.
type Launcher interface {
	// Interactive opens the chat's screen: a new session while c.SessionID is pending, else that session resumed.
	Interactive(c registry.Chat, s launch.Spec, prompt string) (terminal.Command, error)
	// Turn runs one headless turn on text and exits.
	Turn(c registry.Chat, s launch.Spec, text string) (terminal.Command, error)
	// TurnResult reads what Turn's process printed.
	TurnResult(stdout []byte) (sessionID, answer, turnError string, err error)
	// Fork opens a copy of from's conversation as c's first session; headless forks run prompt as a Turn.
	Fork(from, c registry.Chat, s launch.Spec, headless bool, prompt string) (terminal.Command, error)
}

// Interrupter stops the running turn by the engine's own means.
type Interrupter interface {
	Interrupt(ctx context.Context, c registry.Chat) error
}

// Renamer pushes a name into the engine's own record of the chat.
type Renamer interface {
	Rename(ctx context.Context, c registry.Chat, name string) error
}

// Stopper ends the chat's process cleanly.
type Stopper interface {
	Stop(ctx context.Context, c registry.Chat) error
}

// Retuner changes model or effort without a restart.
type Retuner interface {
	Retune(ctx context.Context, c registry.Chat, model, effort string) error
}

// Selector makes c the chat its own process shows.
type Selector interface {
	Select(ctx context.Context, c registry.Chat) error
}

// Performer runs an op inside the chat's own adapter process; the waker's Perform calls it.
type Performer interface {
	Perform(ctx context.Context, c registry.Chat, kind, arg string) error
}

// HostSharer is an engine whose one process hosts several chats: a stop
// never signals a process that SharedHost says serves another running chat.
type HostSharer interface {
	SharedHost(ctx context.Context, reg *registry.Registry, c registry.Chat) (bool, error)
}

// HomeVar is an engine whose home directory is set by one environment
// variable; new --home stores the home under it in the launch spec.
type HomeVar interface {
	HomeVar() string
}

// ErrNoRoute is a capability that cannot act on this chat; the verb then falls back to the terminal or reports Why.
type ErrNoRoute struct{ Engine, What, Why string }

func (e *ErrNoRoute) Error() string {
	return e.Engine + " cannot " + e.What + ": " + e.Why
}

// openRegistry opens the registry of this process's state.
func openRegistry(ctx context.Context) (*registry.Registry, error) {
	path, err := paths.Database()
	if err != nil {
		return nil, err
	}
	return registry.Open(ctx, path)
}

// ask runs an op in the chat's own process through the registry.
func ask(ctx context.Context, chatID, kind, arg string) error {
	reg, err := openRegistry(ctx)
	if err != nil {
		return err
	}
	defer reg.Close()
	return reg.Ask(ctx, chatID, kind, arg)
}

// runQuiet runs an engine command that is no turn (a rename of a stored
// session) with the chat's launch environment and CROSSCHAT_OFF=1, so its
// hooks record nothing; it waits up to a minute.
func runQuiet(ctx context.Context, s launch.Spec, c registry.Chat, argv []string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = s.Dir
	if cmd.Dir == "" {
		cmd.Dir = c.Directory
	}
	cmd.Env = os.Environ()
	for k, v := range s.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "CROSSCHAT_OFF=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", c.Engine, strings.Join(argv[1:], " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
