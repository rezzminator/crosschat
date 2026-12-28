// Package paths names where crosschat keeps its state: the state directory,
// the database inside it and the log file.
//
//   - StateDir, StateDirOf (another process's): ${CROSSCHAT_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/crosschat}
//   - Database: {state}/crosschat.db
//   - LaunchDir: {state}/launch, the one-shot launch scripts
//   - ConfigFile: ${XDG_CONFIG_HOME:-$HOME/.config}/crosschat/{name}, a file the user keeps
//   - WriteFile: a file replaced whole, for every writer of one
//   - LogDir: ${PLUGIN_LOG_DIR}/crosschat, else {state}/logs (the level files live there)
package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// StateDir is the directory holding the database; an unset HOME with no
// override is an error, never a relative path.
func StateDir() (string, error) { return StateDirOf(os.Getenv) }

// StateDirOf is the state directory a process with the environment getenv uses.
func StateDirOf(getenv func(string) string) (string, error) {
	if dir := getenv("CROSSCHAT_STATE"); dir != "" {
		return dir, nil
	}
	if xdg := getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "crosschat"), nil
	}
	home := getenv("HOME")
	if home == "" {
		return "", errors.New("crosschat state directory: HOME is unset and neither CROSSCHAT_STATE nor XDG_STATE_HOME is set")
	}
	return filepath.Join(home, ".local", "state", "crosschat"), nil
}

// Database is the path of the one SQLite registry.
func Database() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "crosschat.db"), nil
}

// LaunchDir is the private directory of the one-shot launch scripts.
func LaunchDir() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "launch"), nil
}

// LogDir is the directory of the level files: ${PLUGIN_LOG_DIR}/crosschat,
// else {state}/logs. An unresolvable state directory is an error: logging is off.
func LogDir() (string, error) {
	if dir := os.Getenv("PLUGIN_LOG_DIR"); dir != "" {
		return filepath.Join(dir, "crosschat"), nil
	}
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "logs"), nil
}

// ConfigFile is the path of the user's own file name.
func ConfigFile(name string) (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "crosschat", name), nil
	}
	home := os.Getenv("HOME")
	if home == "" {
		return "", errors.New("HOME is unset and XDG_CONFIG_HOME is not set")
	}
	return filepath.Join(home, ".config", "crosschat", name), nil
}

// WriteFile replaces path whole, with mode and any missing folder: written
// beside it, then renamed over it.
func WriteFile(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".write-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	// without this a crash after the rename can leave the file empty
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
