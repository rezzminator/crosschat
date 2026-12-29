package cli

import (
	"errors"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
	"github.com/rezzminator/crosschat/internal/tools"
)

// Exit codes of every verb (spec section 14).
const (
	exitDone         = 0 // done
	exitFailed       = 1 // failed: the line on stderr says what
	exitUsage        = 2 // usage, or an ambiguous address
	exitNotRunning   = 3 // the chat is not running and the verb needs it running
	exitNoChat       = 4 // no such chat
	exitTimedOut     = 5 // answer timed out: delivered, the chat is still working
	exitNotDelivered = 6 // not delivered
	exitInterleaved  = 7 // answered, but another message reached the chat during the wait
	exitTurnError    = 8 // the turn ended in an error
	exitNoTerminal   = 9 // the verb needs a terminal this chat does not have
)

// exitCode is the exit code err stands for.
func exitCode(err error) int {
	var notFound *address.ErrNotFound
	var ambiguous *address.ErrAmbiguous
	switch {
	case err == nil:
		return exitDone
	case errors.As(err, &notFound), errors.Is(err, registry.ErrNoChat):
		return exitNoChat
	case errors.As(err, &ambiguous), errors.Is(err, errUsage):
		return exitUsage
	case errors.Is(err, tools.ErrNotRunning), errors.Is(err, terminal.ErrOwnerEnded):
		return exitNotRunning
	case errors.Is(err, terminal.ErrNoTerminal):
		return exitNoTerminal
	case errors.Is(err, tools.ErrAskTimeout):
		return exitTimedOut
	case errors.Is(err, tools.ErrAskUndelivered):
		return exitNotDelivered
	case errors.Is(err, tools.ErrAskSuperseded):
		return exitInterleaved
	case errors.Is(err, tools.ErrAskTurnFailed):
		return exitTurnError
	}
	return exitFailed
}
