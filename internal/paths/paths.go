// Package paths names where crosschat keeps its state: the state directory,
// the database inside it and the log file.
//
//   - StateDir, StateDirOf (another process's): ${CROSSCHAT_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/crosschat}
//   - Database: {state}/crosschat.db
//   - LaunchDir: {state}/launch, the one-shot launch scripts
//   - LogDir: ${PLUGIN_LOG_DIR}/crosschat, else {state}/logs (the level files live there)
package paths

import (
	"errors"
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
