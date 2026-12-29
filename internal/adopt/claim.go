package adopt

import (
	"context"
	"errors"
	"slices"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/terminal"
)

// claim makes p the process of the chat crosschat started it for, when that
// chat's recorded one runs p as a child of its own, as pfm's seat host does:
// else the live process above p would read as another chat's. The chat is the
// one p's environment names, still waiting for its first session, in p's
// terminal, and neither it nor any process between the two is an engine: one run
// from inside a chat inherits that environment and claims nothing. Nor does a
// launch of the engine that shows no chat, as `codex exec` does.
func claim(ctx context.Context, reg *registry.Registry, name string, a engine.Adopter, p proc.Process, env map[string]string) error {
	getenv := func(k string) string { return env[k] }
	chatID := getenv("CROSSCHAT_CHAT")
	if chatID == "" {
		return nil
	}
	c, err := reg.Get(ctx, chatID)
	if errors.Is(err, registry.ErrNoChat) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Engine != name || !c.Running() || !c.Pending() || c.HostPID == 0 || c.HostPID == p.PID {
		return nil
	}
	up, err := ancestors(p.PID)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(up, func(a proc.Process) bool { return a.PID == c.HostPID && a.Start == c.HostStart })
	if at < 0 || slices.ContainsFunc(up[:at+1], func(a proc.Process) bool { _, engine := adopterOf(a.Args); return engine != nil }) {
		return nil
	}
	if c.Terminal != "" {
		ref, err := terminal.Of(ctx, p, getenv)
		if err != nil {
			return err
		}
		if string(ref) != c.Terminal {
			return nil
		}
	}
	dir, dirErr := proc.Dir(p.PID)
	_, err = a.Adopt(engine.Running{Process: p, Env: env, Dir: dir})
	if errors.Is(err, engine.ErrNotAChat) {
		return nil
	}
	if err != nil && !errors.Is(err, engine.ErrNoSession) {
		return errors.Join(err, dirErr)
	}
	_, err = reg.Set(ctx, c.ChatID, registry.Patch{Host: &p})
	return err
}
