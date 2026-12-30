package terminal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/rezzminator/crosschat/internal/paths"
)

// inlineMax is the most bytes of a command's arguments handed to tmux as they
// are. tmux carries them in one client message of at most 16384 bytes and
// answers "command too long" past it; half leaves room for the rest of the line.
const inlineMax = 8 << 10

var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// launchScript writes the one-shot script that sets cmd's environment, removes
// itself and becomes cmd's argv. It is private, its folder too: it holds the
// environment values, which stay out of every process list.
func launchScript(cmd Command) (string, error) {
	keys := make([]string, 0, len(cmd.Env))
	for k := range cmd.Env {
		if !shellName.MatchString(k) {
			return "", fmt.Errorf("terminal: environment name %q cannot be set for a launch line this long", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("#!/bin/sh\n/bin/rm -f -- \"$0\"\n")
	for _, k := range keys {
		b.WriteString("export " + k + "=" + shellWord(cmd.Env[k]) + "\n")
	}
	b.WriteString("exec")
	for _, a := range cmd.Argv {
		b.WriteString(" " + shellWord(a))
	}
	b.WriteString("\n")

	dir, err := paths.LaunchDir()
	if err != nil {
		return "", fmt.Errorf("terminal: the launch script: %w", err)
	}
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.Chmod(dir, 0o700)); err != nil {
		return "", fmt.Errorf("terminal: the launch script's folder: %w", err)
	}
	f, err := os.CreateTemp(dir, "launch-*")
	if err != nil {
		return "", fmt.Errorf("terminal: the launch script: %w", err)
	}
	_, werr := f.WriteString(b.String())
	if err := errors.Join(werr, f.Chmod(0o700), f.Close()); err != nil {
		return "", errors.Join(fmt.Errorf("terminal: write the launch script %s: %w", f.Name(), err), removeScript(f.Name()))
	}
	return f.Name(), nil
}

// shellWord is s as one word sh reads back byte for byte.
func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// plainWord is a word every shell reads as it stands.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,-]+$`)

// ShellArg is s as one word of a command line someone reads: quoted only where a shell needs it.
func ShellArg(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return shellWord(s)
}

// removeScript removes a script no pane ran; none, or one that removed itself, is nothing to remove.
func removeScript(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("terminal: remove the unused launch script: %w", err)
	}
	return nil
}
