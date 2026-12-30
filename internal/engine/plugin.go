package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// PluginLister is an engine that can say which plugins it loads.
type PluginLister interface {
	// Plugin is the crosschat plugin the engine itself lists as on for its chats of home, "" for none.
	Plugin(ctx context.Context, home string) (string, error)
}

// LaunchLoader is an engine whose launch line loads crosschat: only a chat
// opened without crosschat lacks it.
type LaunchLoader interface{ LoadsAtLaunch() bool }

// ErrNoHome is a home the engine has not set up yet.
var ErrNoHome = errors.New("this home is not set up yet")

// ErrUnopened is an ErrNoHome the engine was never asked about: a plugin may be on there.
var ErrUnopened = fmt.Errorf("%w: never opened, so not asked", ErrNoHome)

// Plugin asks Claude only of a home whose state it already keeps: asked of any
// other, `claude` writes a new state file and a backups folder there.
func (Claude) Plugin(ctx context.Context, home string) (string, error) {
	var list []struct {
		ID, Version string
		Enabled     bool
	}
	env, err := claudeEnv(home)
	if err != nil {
		return "", err
	}
	if err := says(ctx, &list, env, "claude", "plugin", "list", "--json"); err != nil {
		return "", err
	}
	for _, p := range list {
		if p.Enabled && strings.HasPrefix(p.ID, "crosschat@") {
			return p.ID + " " + p.Version, nil
		}
	}
	return "", nil
}

// claudeEnv is the environment in which `claude` reads home's own state,
// ErrUnopened when it has none.
func claudeEnv(home string) ([]string, error) {
	_, err := os.Stat(filepath.Join(home, ".claude.json"))
	if err == nil {
		return append(os.Environ(), "CLAUDE_CONFIG_DIR="+home), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// Without the variable Claude keeps the default home's state beside the folder.
	user := os.Getenv("HOME")
	if user == "" || filepath.Clean(home) != filepath.Join(user, ".claude") {
		return nil, ErrUnopened
	}
	if _, err := os.Stat(filepath.Join(user, ".claude.json")); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrUnopened
	} else if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "CLAUDE_CONFIG_DIR=") }), nil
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
	if err := says(ctx, &list, append(os.Environ(), "CODEX_HOME="+home), "codex", "mcp", "list", "--json"); err != nil {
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
	if err := says(ctx, &cfg, append(os.Environ(), "CROSSCHAT_OFF=1"), "opencode", "debug", "config"); err != nil {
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

// Plugin is the extension file omp's settings name; omp's chats need none of
// it to be crosschat's, as crosschat starts them with the extension.
func (OMP) Plugin(ctx context.Context, home string) (string, error) {
	if _, err := os.Stat(home); errors.Is(err, fs.ErrNotExist) { // omp would set the folder up
		return "", ErrNoHome
	}
	var set struct{ Value []string }
	if err := says(ctx, &set, append(os.Environ(), "PI_CODING_AGENT_DIR="+home, "OMP_PROFILE=", "PI_PROFILE="), "omp", "config", "get", "extensions", "--json"); err != nil {
		return "", err
	}
	for _, path := range set.Value {
		if strings.Contains(path, "crosschat") {
			return path, nil
		}
	}
	return "", nil
}

// LoadsAtLaunch says that a chat crosschat starts has the extension without it
// being installed.
func (OMP) LoadsAtLaunch() bool { return true }

// says decodes the JSON an engine's own command prints, run outside any
// project in env. Its output goes to a file: OpenCode exits before a
// pipe has taken the whole of it.
func says(ctx context.Context, into any, env []string, argv ...string) error {
	out, err := os.CreateTemp("", "crosschat-says-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = "/", env, out, &stderr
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
