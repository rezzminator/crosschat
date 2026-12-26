package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/tools"
	"github.com/rezzminator/crosschat/internal/watch"
)

// watchFlags are every flag of the watch verb: the chat watcher's, and the
// engine entry's (--engine, --host-pid, see runWatch).
var watchFlags = map[string]bool{
	"transitions": false, "no-working": false, "quiet-after": true, "idle-after": true, "on-idle": true,
	"on-exit": true, "once": false, "poll": true, "engine": true, "host-pid": true,
}

// secondsFlags copies each named whole-seconds flag of c into args as a
// number; ok is false (and the usage error printed) for a bad value.
func secondsFlags(e env, c command, verb string, args map[string]any, names ...string) bool {
	for _, n := range names {
		v, ok := c.flags[n]
		if !ok {
			continue
		}
		secs, err := strconv.Atoi(v)
		if err != nil {
			usageError(e, verb, "--%s %q is not a number of seconds", n, v)
			return false
		}
		args[strings.ReplaceAll(n, "-", "_")] = secs
	}
	return true
}

// senderOf is the chat a message is from: --from when given, else the chat
// this process runs inside, nil for a shell.
func senderOf(ctx context.Context, reg *registry.Registry, c command) (*registry.Chat, error) {
	if from, ok := c.flags["from"]; ok {
		chat, err := address.Resolve(ctx, reg, from)
		if err != nil {
			return nil, err
		}
		return &chat, nil
	}
	return detectCaller(ctx, reg)
}

func runCall(ctx context.Context, e env, c command) int {
	args := map[string]any{}
	positional := c.positional
	if to, ok := c.flags["to"]; ok {
		targets := strings.Split(to, ",")
		for _, t := range targets {
			if t == "" {
				return usageError(e, "call", "--to %q has an empty address", to)
			}
		}
		args["targets"] = targets
	} else {
		if len(positional) == 0 {
			return usageError(e, "call", "needs TO and MESSAGE")
		}
		args["to"], positional = positional[0], positional[1:]
	}
	switch file, hasFile := c.flags["file"]; {
	case hasFile && len(positional) != 0:
		return usageError(e, "call", "--file replaces the MESSAGE argument")
	case hasFile:
		body, err := readInput(file)
		if err != nil {
			return fail(e, fmt.Errorf("call: read --file: %w", err))
		}
		args["message"] = string(body)
	case len(positional) != 1:
		return usageError(e, "call", "needs TO and MESSAGE")
	default:
		args["message"] = positional[0]
	}
	if c.has("force-now") {
		args["force_now"] = true
	}
	if c.has("wake") {
		args["wake"] = true
	}
	if len(c.multi["then"]) > 0 {
		args["then"] = c.multi["then"]
	}
	if !secondsFlags(e, c, "call", args, "wait") {
		return exitUsage
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		caller, err := senderOf(ctx, reg, c)
		if err != nil {
			return fail(e, err)
		}
		return printTool(ctx, e, c, reg, caller, "call", args)
	})
}

// progressTo prints what an awaited chat does meanwhile on stderr, stdout
// keeping the answer alone.
func progressTo(ctx context.Context, e env) context.Context {
	return tools.WithProgress(ctx, func(line string) { fmt.Fprintln(e.stderr, line) })
}

func runAsk(ctx context.Context, e env, c command) int {
	args := map[string]any{"to": c.positional[0], "message": c.positional[1], "now": c.has("now")}
	if !secondsFlags(e, c, "ask", args, "timeout", "settle") {
		return exitUsage
	}
	if c.has("progress") {
		ctx = progressTo(ctx, e)
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		caller, err := detectCaller(ctx, reg)
		if err != nil {
			return fail(e, err)
		}
		return printTool(ctx, e, c, reg, caller, "ask", args)
	})
}

// runStatus is status; the exit code is 3 for an ended chat.
func runStatus(ctx context.Context, e env, c command) int {
	args := map[string]any{"chat": c.positional[0], "summary": c.has("summary"), "ask": c.has("ask")}
	copyFlags(c, args, "engine", "model")
	var data any
	inner := e
	inner.data = &data
	code := withRegistry(ctx, inner, func(reg *registry.Registry) int {
		return printTool(ctx, inner, c, reg, nil, "status", args)
	})
	if e.data != nil {
		*e.data = data
	}
	if code == exitDone && stateOf(data) == registry.StateEnded {
		return exitNotRunning
	}
	return code
}

// stateOf is the "state" a tool's structured result carries.
func stateOf(data any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	var s struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(b, &s)
	return s.State
}

func runSchedule(ctx context.Context, e env, c command) int {
	if len(c.positional) == 0 {
		return usageError(e, "schedule", "needs set, ls or rm")
	}
	sub, rest := c.positional[0], c.positional[1:]
	args := map[string]any{"action": sub}
	switch sub {
	case "set":
		copyFlags(c, args, "every", "in", "at", "prompt", "chat")
		if c.has("wake") {
			args["wake"] = true
		}
		if len(rest) > 1 {
			return usageError(e, "schedule", "set takes at most one CHAT")
		}
		if len(rest) == 1 {
			if _, dup := args["chat"]; dup {
				return usageError(e, "schedule", "give the chat once, as CHAT or --chat")
			}
			args["chat"] = rest[0]
		}
	case "ls":
		if len(rest) != 0 {
			return usageError(e, "schedule", "ls takes no arguments")
		}
		if c.has("fired") {
			args["fired"] = true
		}
	case "rm":
		id, err := strconv.ParseInt(strings.Join(rest, ""), 10, 64)
		if len(rest) != 1 || err != nil {
			return usageError(e, "schedule", "rm takes one schedule id")
		}
		args["id"] = id
	default:
		return usageError(e, "schedule", "%q is not set, ls or rm", sub)
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		caller, err := detectCaller(ctx, reg)
		if err != nil {
			return fail(e, err)
		}
		return printTool(ctx, e, c, reg, caller, "schedule", args)
	})
}

// runWatchVerb is watch: the engines' own entry (--engine, --host-pid) or
// the chat watcher.
func runWatchVerb(ctx context.Context, e env, c command) int {
	if c.has("engine") || c.has("host-pid") {
		return runWatch(ctx, e, c)
	}
	return runWatchChats(ctx, e, c)
}

func runWatchChats(ctx context.Context, e env, c command) int {
	if len(c.positional) == 0 {
		return usageError(e, "watch", "needs a chat or a glob")
	}
	o := watch.Options{Once: c.has("once"), Transitions: c.has("transitions"), NoWorking: c.has("no-working"), OnIdle: c.flags["on-idle"], OnExit: c.flags["on-exit"], Poll: 2 * time.Second}
	for name, dst := range map[string]*time.Duration{"idle-after": &o.IdleAfter, "quiet-after": &o.QuietAfter, "poll": &o.Poll} {
		v, ok := c.flags[name]
		if !ok {
			continue
		}
		secs, err := strconv.Atoi(v)
		if err != nil || (secs < 0) {
			return usageError(e, "watch", "--%s %q is not a number of seconds", name, v)
		}
		*dst = time.Duration(secs) * time.Second
	}
	if (o.QuietAfter > 0 || o.NoWorking) && !o.Transitions {
		return usageError(e, "watch", "--quiet-after and --no-working need --transitions")
	}
	if o.Poll < time.Second {
		fmt.Fprintf(e.stderr, "crosschat watch: --poll %d is below the 1-second minimum; polling every 1 second\n", int(o.Poll/time.Second))
		o.Poll = time.Second
	}
	return withRegistry(ctx, e, func(reg *registry.Registry) int {
		res, err := watch.Run(ctx, reg, e.stdout, e.stderr, c.positional, o)
		switch {
		case errors.Is(err, context.Canceled):
		case errors.Is(err, watch.ErrBadTarget):
			return fail(e, fmt.Errorf("%w: %w", errUsage, err))
		case err != nil:
			return fail(e, err)
		}
		if len(res.Errors) > 0 {
			for _, name := range slices.Sorted(maps.Keys(res.Errors)) {
				fmt.Fprintf(e.stderr, "crosschat watch: %s: %v\n", name, res.Errors[name])
			}
			return exitFailed
		}
		for _, target := range c.positional {
			if res.Ended[target] != "" {
				return exitNotRunning
			}
		}
		return exitDone
	})
}
