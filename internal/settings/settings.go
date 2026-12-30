// Package settings is the settings file, written by hand or by a program that
// manages this machine's engines: each engine's named homes, the one a new chat
// takes, and the program that starts the engine.
//
//   - Load, Path, Config, Engine: this file.
//   - Engine.Home: a home's name, or a path, as a folder.
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rezzminator/crosschat/internal/paths"
	"github.com/rezzminator/crosschat/internal/registry"
)

// Engine is what the file says of one engine.
type Engine struct {
	// Bin starts the engine in place of its command on PATH; it takes the engine's own arguments, with the home
	// in the engine's own variable.
	Bin string `json:"bin"`
	// Homes are the engine's configuration folders by name.
	Homes map[string]string `json:"homes"`
	// Default names the home of a chat whose caller names none and has none to pass on; "" = the engine's own.
	Default string `json:"default"`
}

// Config is the settings file; the zero Config is no file.
type Config struct {
	Engines map[string]Engine `json:"engines"`
}

// Path is the settings file: ${XDG_CONFIG_HOME:-$HOME/.config}/crosschat/settings.json.
func Path() (string, error) {
	path, err := paths.ConfigFile("settings.json")
	if err != nil {
		return "", fmt.Errorf("settings file: %w", err)
	}
	return path, nil
}

// Load reads the settings file; a missing file is the zero Config, an
// unreadable or malformed one an error that names it.
func Load() (Config, error) {
	path, err := Path()
	if err != nil {
		return Config{}, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("settings file: %w", err)
	}
	cfg, err := parse(raw)
	if err != nil {
		return Config{}, fmt.Errorf("settings file %s: %w", path, err)
	}
	return cfg, nil
}

var homeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]*$`)

func parse(raw []byte) (Config, error) {
	var cfg Config
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields() // a misspelt key would otherwise start chats on the wrong home
	if err := d.Decode(&cfg); err != nil {
		return cfg, err
	}
	if d.More() {
		return cfg, errors.New("more than one JSON value")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Engines)) {
		e := cfg.Engines[name]
		if !slices.Contains(registry.Engines, name) {
			return cfg, fmt.Errorf("engines.%s: want claude, codex, opencode or omp", name)
		}
		e.Bin = expand(e.Bin)
		if strings.Contains(e.Bin, "/") && !filepath.IsAbs(e.Bin) {
			return cfg, fmt.Errorf("engines.%s.bin: %q is neither a command nor an absolute path", name, e.Bin)
		}
		for _, h := range e.Names() {
			if !homeName.MatchString(h) {
				return cfg, fmt.Errorf("engines.%s.homes: %q is not a name (letters, digits, _ . @ -, starting with a letter or digit)", name, h)
			}
			if e.Homes[h] = expand(e.Homes[h]); !filepath.IsAbs(e.Homes[h]) {
				return cfg, fmt.Errorf("engines.%s.homes.%s: %q is not an absolute path", name, h, e.Homes[h])
			}
		}
		if _, ok := e.Homes[e.Default]; e.Default != "" && !ok {
			return cfg, fmt.Errorf("engines.%s.default: %q is none of its homes", name, e.Default)
		}
		cfg.Engines[name] = e
	}
	return cfg, nil
}

// expand is path with a leading ~/ as this user's home.
func expand(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(os.Getenv("HOME"), rest)
	}
	return path
}

// Names are the names of e's homes, sorted.
func (e Engine) Names() []string { return slices.Sorted(maps.Keys(e.Homes)) }

// Home is the folder text means: a name of e's homes, else a path as given.
// With homes named, a bare word that names none of them is an error.
func (e Engine) Home(text string) (string, error) {
	if home, ok := e.Homes[text]; ok {
		return home, nil
	}
	if len(e.Homes) == 0 || strings.Contains(text, "/") {
		return text, nil
	}
	return "", fmt.Errorf("no home is named %q: want %s, or a path", text, strings.Join(e.Names(), ", "))
}
