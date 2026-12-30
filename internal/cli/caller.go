package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/adopt"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

// errNoCaller is a verb acting on the caller run where no chat is found;
// a usage error (exit 2).
var errNoCaller error = noCaller{}

type noCaller struct{}

func (noCaller) Error() string {
	return "this process runs inside no chat crosschat knows; name one with --chat"
}
func (noCaller) Is(target error) bool { return target == errUsage }

// callerOf is the one caller detection of every verb: --chat when given,
// else the chat this process runs inside, from CROSSCHAT_SESSION (OpenCode
// shells), PI_SESSION_ID (omp shells), CODEX_THREAD_ID, or the nearest ancestor
// process the registry holds as a running chat's host. nil, nil when required is false and none is found.
func callerOf(ctx context.Context, reg *registry.Registry, c command, required bool) (*registry.Chat, error) {
	if text, ok := c.flags["chat"]; ok {
		chat, err := address.Resolve(ctx, reg, text)
		if err != nil {
			return nil, err
		}
		return &chat, nil
	}
	chat, err := detectCaller(ctx, reg)
	if err != nil {
		return nil, err
	}
	if chat == nil && required {
		return nil, errNoCaller
	}
	return chat, nil
}

// detectCaller is the recorded chat this process runs inside; after a miss it
// looks once more with the chats no hook reported brought in.
func detectCaller(ctx context.Context, reg *registry.Registry) (*registry.Chat, error) {
	chat, err := recordedCaller(ctx, reg)
	if chat != nil || err != nil {
		return chat, err
	}
	// Another process that could not be read does not hide a caller the scan did record.
	_, scanErr := scanRunning(ctx, reg)
	chat, err = recordedCaller(ctx, reg)
	if chat == nil && scanErr != nil {
		return nil, fmt.Errorf("find the calling chat: %w", errors.Join(scanErr, err))
	}
	return chat, err
}

// scanRunning records the running chats no hook reported; a test replaces it.
var scanRunning = adopt.Scan

func recordedCaller(ctx context.Context, reg *registry.Registry) (*registry.Chat, error) {
	if s := os.Getenv("CROSSCHAT_SESSION"); s != "" {
		return oneSession(ctx, reg, "", s)
	}
	if chat, err := ompCaller(ctx, reg); chat != nil || err != nil {
		return chat, err
	}
	thread := os.Getenv("CODEX_THREAD_ID")
	if thread != "" {
		if chat, err := oneSession(ctx, reg, "codex", thread); chat != nil || err != nil {
			return chat, err
		}
	}
	ancestors, err := proc.Ancestors(os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("find the calling chat: %w", err)
	}
	if thread != "" {
		host, err := engine.Codex{}.Host(ancestors, "")
		if err != nil {
			return nil, fmt.Errorf("find the calling chat: %w", err)
		}
		return engine.CodexBeside(ctx, reg, host, engine.Codex{}.Home(), thread)
	}
	// The registry already holds each chat's host by pid and start time:
	// the nearest ancestor it names is the caller's engine process.
	for _, p := range ancestors {
		for _, name := range registry.Engines {
			chats, err := reg.OnHost(ctx, name, p.PID, p.Start)
			if err != nil {
				return nil, err
			}
			if len(chats) == 1 {
				return &chats[0], nil
			}
		}
	}
	return nil, nil
}

// ompCaller is the omp chat whose shell this process runs in. An engine started
// from such a shell inherits what names it: a chat nearer than omp's process is
// the caller then, and nil is returned. A command omp's daemon runs is under
// neither, and its variables alone name the chat.
func ompCaller(ctx context.Context, reg *registry.Registry) (*registry.Chat, error) {
	session := engine.OMPSession(os.Getenv)
	if session == "" {
		return nil, nil
	}
	chat, err := oneSession(ctx, reg, "omp", session)
	if chat == nil || err != nil {
		return nil, err
	}
	ancestors, err := proc.Ancestors(os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("find the calling chat: %w", err)
	}
	for _, p := range ancestors {
		if p.PID == chat.HostPID && p.Start == chat.HostStart {
			return chat, nil
		}
		if (engine.Codex{}).Candidate(p.Args) { // its shared server is no chat's host
			return nil, nil
		}
		for _, name := range registry.Engines {
			chats, err := reg.OnHost(ctx, name, p.PID, p.Start)
			if err != nil {
				return nil, err
			}
			if len(chats) > 0 {
				return nil, nil
			}
		}
	}
	return chat, nil
}

func oneSession(ctx context.Context, reg *registry.Registry, eng, session string) (*registry.Chat, error) {
	if eng != "" {
		c, ok, err := reg.BySession(ctx, eng, session)
		if err != nil || !ok {
			return nil, err
		}
		return &c, nil
	}
	cs, err := reg.ByAnySession(ctx, session)
	if err != nil || len(cs) != 1 {
		return nil, err
	}
	return &cs[0], nil
}
