// Package link reaches another machine's crosschat over SSH: the links file, the
// {link}:{chat} address every chat verb splits, the one ssh door, and the
// gathered listing.
//
//   - Load, Config.Save, Config.SelfName (link.go): the links file, its unknown keys kept.
//   - Parse (address.go): a target split into a link and its chat, or left local.
//   - Run, Unreachable (ssh.go): one remote crosschat command through the one ssh exec.
//   - Gather (gather.go): every link's `ls --json` side by side, 5 s each.
//   - WithReplyVia, ReplyVia (reply.go): the reply address a far call's envelope names.
package link

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Link is one linked machine: the ssh host and the crosschat path there ("" = crosschat on PATH).
type Link struct {
	Host string
	Bin  string
	rest map[string]json.RawMessage // keys this build does not know, written back unchanged
}

// Config is the links file: this machine's own name and its links.
type Config struct {
	Self  string
	Links map[string]Link
	rest  map[string]json.RawMessage
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ValidateName refuses a link or self name an address could not carry.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%q is not a link name (letters, digits, _ . -, starting with a letter or digit)", name)
	}
	return nil
}

// ValidateHost refuses an ssh host ssh would read as an option or that holds a space.
func ValidateHost(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\n") {
		return fmt.Errorf("%q is not an ssh host", host)
	}
	return nil
}

// Path is the links file: ${XDG_CONFIG_HOME:-$HOME/.config}/crosschat/links.json.
func Path() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "crosschat", "links.json"), nil
	}
	home := os.Getenv("HOME")
	if home == "" {
		return "", errors.New("links file: HOME is unset and XDG_CONFIG_HOME is not set")
	}
	return filepath.Join(home, ".config", "crosschat", "links.json"), nil
}

// Load reads the links file; a missing file is an empty Config, an unreadable or malformed one an error.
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
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg := Config{Links: map[string]Link{}, rest: map[string]json.RawMessage{}}
	for key, value := range top {
		switch key {
		case "self":
			err = json.Unmarshal(value, &cfg.Self)
		case "links":
			var links map[string]map[string]json.RawMessage
			if err = json.Unmarshal(value, &links); err == nil {
				for name, fields := range links {
					l := Link{rest: map[string]json.RawMessage{}}
					for k, v := range fields {
						switch k {
						case "host":
							err = errors.Join(err, json.Unmarshal(v, &l.Host))
						case "bin":
							err = errors.Join(err, json.Unmarshal(v, &l.Bin))
						default:
							l.rest[k] = v
						}
					}
					cfg.Links[name] = l
				}
			}
		default:
			cfg.rest[key] = value
		}
		if err != nil {
			return Config{}, fmt.Errorf("parse %s: key %q: %w", path, key, err)
		}
	}
	return cfg, nil
}

// Names is the link names in order.
func (c Config) Names() []string {
	names := make([]string, 0, len(c.Links))
	for name := range c.Links {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Save writes the file at mode 0600 through a rename, every key Load did not know kept as read.
func (c Config) Save() error {
	path, err := Path()
	if err != nil {
		return err
	}
	top := map[string]any{}
	for key, value := range c.rest {
		top[key] = value
	}
	top["self"] = c.Self
	links := map[string]map[string]any{}
	for name, l := range c.Links {
		fields := map[string]any{}
		for key, value := range l.rest {
			fields[key] = value
		}
		fields["host"], fields["bin"] = l.Host, l.Bin
		links[name] = fields
	}
	top["links"] = links
	raw, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return fmt.Errorf("encode links: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "links-*.tmp")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	_, werr := tmp.Write(append(raw, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp.Name(), 0o600)); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// SelfName is the name this machine's own rows carry: the configured one, else the host name up to its first dot.
func (c Config) SelfName() (string, error) {
	if c.Self != "" {
		return c.Self, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("self name: host name: %w", err)
	}
	host, _, _ = strings.Cut(host, ".")
	return host, nil
}

// With is c with link name set; Without is c without it. Neither changes c.
func (c Config) With(name string, l Link) Config {
	links := map[string]Link{name: l}
	for key, value := range c.Links {
		if key != name {
			links[key] = value
		}
	}
	c.Links = links
	return c
}

func (c Config) Without(name string) Config {
	links := map[string]Link{}
	for key, value := range c.Links {
		if key != name {
			links[key] = value
		}
	}
	c.Links = links
	return c
}
