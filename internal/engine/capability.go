package engine

import (
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/launch"
	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/proc"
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

// ArgumentChecker is an engine that starts no chat with some arguments: new,
// branch and reload ask it before they record anything.
type ArgumentChecker interface {
	CheckArguments(args []string) error
}

// ShellProgram is how a shell runs this crosschat, quoted for it: by its name where PATH has it, else by its path.
func ShellProgram() string {
	if _, err := exec.LookPath("crosschat"); err == nil {
		return "crosschat"
	}
	self, err := ownBinary()
	if err != nil {
		jsonlog.Error("engine", "crosschat is named bare: this binary's path is unknown", "error", err.Error())
		return "crosschat"
	}
	return terminal.ShellArg(self)
}

// SubAgentTeller is an engine that asks crosschat's MCP server for a sub-agent's tools too. A sub-agent gets none:
// ListsForSubAgent tells whether host asked at asked for one, by what the engine wrote before it did; FromSubAgent
// tells a sub-agent's call by its _meta, and is certain.
type SubAgentTeller interface {
	ListsForSubAgent(ctx context.Context, reg *registry.Registry, host proc.Process, asked time.Time) (bool, error)
	FromSubAgent(meta map[string]any) bool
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
// Kind command is one of the engine's own commands, "/name args": *ErrNoRoute
// when the engine runs it only from its input, where the waker then types it.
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

// ErrOtherSession is an op the chat's process refused because it shows another
// session by now: nothing was done, and the process is not the chat's to signal.
var ErrOtherSession = errors.New("its process shows another session")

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
