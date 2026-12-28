package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/jsonlog"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/settings"
)

// settingsOf is what the settings file says of engine name. A file that cannot
// be read stops no chat: it says nothing, and why is logged and returned.
func settingsOf(name string) (settings.Engine, error) {
	cfg, err := settings.Load()
	if err != nil {
		jsonlog.Error("settings", "the settings file is not used", "engine", name, "error", err.Error())
	}
	return cfg.Engines[name], err
}

// homeNamed is the folder text means for engine name, "" for no text: one of
// the engine's named homes, else a path.
func homeNamed(name, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	set, err := settingsOf(name)
	if err != nil && !strings.Contains(text, "/") {
		return "", fmt.Errorf("home %q: %w", text, err)
	}
	return set.Home(text)
}

// birthHome is the home of a new chat whose caller named none, where the file
// names a default: the calling chat's own when it is of the same engine, else
// the default. "" leaves the engine the home it has without crosschat: the one
// its variable names in env or in this process, or its own.
func birthHome(ctx context.Context, reg *registry.Registry, eng engine.Engine, set settings.Engine, env map[string]string) string {
	hv, ok := eng.(engine.HomeVar)
	if !ok || set.Default == "" || env[hv.HomeVar()] != "" || os.Getenv(hv.HomeVar()) != "" {
		return ""
	}
	// A caller that is no chat, a shell or a program, has no home to pass on.
	if self, err := address.Resolve(ctx, reg, "self"); err == nil && self.Engine == eng.Name() {
		if self.Home == engine.Home(eng.Name()) {
			return ""
		}
		return self.Home
	}
	return set.Homes[set.Default]
}

// homeText describes new's home; Listed adds the names the settings file holds.
const homeText = "The engine's configuration folder (its account); default this chat's own when it runs the same engine."

// Listed is Specs as a surface registers them now, new's home naming the homes
// the settings file holds.
func Listed() []Spec {
	cfg, err := settings.Load()
	if err != nil {
		jsonlog.Error("settings", "the tools name no homes", "error", err.Error())
		return Specs
	}
	var named []string
	for _, name := range registry.Engines {
		e := cfg.Engines[name]
		homes := e.Names()
		if at := slices.Index(homes, e.Default); at >= 0 {
			homes[at] += " (default)"
		}
		if len(homes) > 0 {
			named = append(named, name+" "+strings.Join(homes, ", "))
		}
	}
	if len(named) == 0 {
		return Specs
	}
	specs := slices.Clone(Specs)
	at := slices.IndexFunc(specs, func(s Spec) bool { return s.Name == "new" })
	// A home's name holds nothing JSON escapes (settings.homeName).
	specs[at].InputSchema = json.RawMessage(strings.Replace(string(specs[at].InputSchema), homeText, homeText+" By name: "+strings.Join(named, "; ")+".", 1))
	return specs
}
