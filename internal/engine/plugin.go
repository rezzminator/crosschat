package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
)

// PluginLister is an engine that can say which plugins it loads.
type PluginLister interface {
	// Plugin is the crosschat plugin the engine itself lists as on for its chats of home, "" for none.
	Plugin(ctx context.Context, home string) (string, error)
}

// ErrNoHome is a home the engine has not made yet, so no plugin is there.
var ErrNoHome = errors.New("this home is not made yet")

func (Claude) Plugin(ctx context.Context, home string) (string, error) {
	var list []struct {
		ID, Version string
		Enabled     bool
	}
	if err := says(ctx, &list, "CLAUDE_CONFIG_DIR="+home, "claude", "plugin", "list", "--json"); err != nil {
		return "", err
	}
	for _, p := range list {
		if p.Enabled && strings.HasPrefix(p.ID, "crosschat@") {
			return p.ID + " " + p.Version, nil
		}
	}
	return "", nil
}

// Plugin is told by the plugin's MCP server, which Codex lists for the plugin
// and for one set by hand in its config alike; `codex plugin list` asks remote
// catalogs first and can take minutes.
func (Codex) Plugin(ctx context.Context, home string) (string, error) {
	if _, err := os.Stat(home); errors.Is(err, fs.ErrNotExist) { // `codex` refuses to run there
		return "", ErrNoHome
	}
	var list []struct {
		Name      string
		Enabled   bool
		Transport struct{ Command string }
	}
	if err := says(ctx, &list, "CODEX_HOME="+home, "codex", "mcp", "list", "--json"); err != nil {
		return "", err
	}
	for _, s := range list {
		if s.Enabled && s.Name == "crosschat" {
			return "MCP server " + s.Transport.Command, nil
		}
	}
	return "", nil
}

// Plugin is found by its path: OpenCode names a plugin by nothing else, and
// lists the files of its plugins folder beside those its config names.
func (OpenCode) Plugin(ctx context.Context, _ string) (string, error) {
	var cfg struct {
		Plugin []json.RawMessage // a path, or [path, options]
	}
	if err := says(ctx, &cfg, "CROSSCHAT_OFF=1", "opencode", "debug", "config"); err != nil {
		return "", err
	}
	for _, raw := range cfg.Plugin {
		var spec string
		if json.Unmarshal(raw, &spec) != nil {
			var with []json.RawMessage
			if json.Unmarshal(raw, &with) != nil || len(with) == 0 || json.Unmarshal(with[0], &spec) != nil {
				return "", fmt.Errorf("opencode debug config: plugin %s is no path", raw)
			}
		}
		if strings.Contains(spec, "crosschat") {
			return spec, nil
		}
	}
	return "", nil
}

// says decodes the JSON an engine's own command prints, run outside any
// project with env added. Its output goes to a file: OpenCode exits before a
// pipe has taken the whole of it.
func says(ctx context.Context, into any, env string, argv ...string) error {
	out, err := os.CreateTemp("", "crosschat-says-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = "/", append(os.Environ(), env), out, &stderr
	what := strings.Join(argv, " ")
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		first, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		return fmt.Errorf("%s: %w %s", what, err, first)
	}
	raw, err := os.ReadFile(out.Name())
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
