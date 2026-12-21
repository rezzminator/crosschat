package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// sshExit is the exit status ssh itself reports for its own failure.
const sshExit = 255

// connectTimeout is ssh's ConnectTimeout, in seconds.
const connectTimeout = "10"

// remotePath puts ~/.local/bin and Homebrew ahead of sshd's bare PATH on the far side.
const remotePath = `PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH" `

// UnreachableError is a link whose ssh failed: the line the user sees is `link {name} unreachable: {why}`.
type UnreachableError struct{ Link, Why string }

func (e *UnreachableError) Error() string { return "link " + e.Link + " unreachable: " + e.Why }

// Binary is the ssh program: $CROSSCHAT_SSH (tests), else ssh. The one place a process learns it.
func Binary() string {
	if bin := os.Getenv("CROSSCHAT_SSH"); bin != "" {
		return bin
	}
	return "ssh"
}

// Argv is the ssh arguments (after the program) that run words on link l: a tty only for tty.
func Argv(l Link, tty bool, words []string) []string {
	bin := l.Bin
	if bin == "" {
		bin = "crosschat"
	}
	quoted := make([]string, 0, len(words)+1)
	for _, word := range append([]string{bin}, words...) {
		quoted = append(quoted, "'"+strings.ReplaceAll(word, "'", `'\''`)+"'")
	}
	argv := []string{}
	if tty {
		argv = append(argv, "-t")
	}
	return append(argv, "-o", "BatchMode=yes", "-o", "ConnectTimeout="+connectTimeout, "--", l.Host,
		remotePath+strings.Join(quoted, " "))
}

// Run runs `crosschat words…` on the link named name, the one ssh exec every remote call takes. The
// remote command's stdout streams to stdout; its stderr (not with a tty) is held and written to stderr
// once the run is known to have reached the machine. It returns the remote exit code, or an
// *UnreachableError when ssh itself failed or ctx ended first.
func Run(ctx context.Context, name string, l Link, tty bool, words []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, Binary(), Argv(l, tty, words)...)
	cmd.WaitDelay = time.Second
	cmd.Stdout = stdout
	var held bytes.Buffer
	if tty {
		// with -t the remote stderr comes through the pty on stdout; ssh's own stderr is shown
		// as it comes and kept for the unreachable line
		cmd.Stdin, cmd.Stderr = stdin, io.MultiWriter(stderr, &held)
	} else {
		cmd.Stderr = &held
	}
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return 1, &UnreachableError{name, "no answer before the deadline"}
	case errors.As(err, &exit) && exit.ExitCode() == sshExit:
		return 1, &UnreachableError{name, lastLine(held.String(), "ssh exited 255")}
	case errors.As(err, &exit):
	case err != nil:
		return 1, &UnreachableError{name, "run " + Binary() + ": " + err.Error()}
	}
	if tty {
		held.Reset()
	}
	if _, werr := stderr.Write(held.Bytes()); werr != nil {
		return 1, fmt.Errorf("write remote stderr: %w", werr)
	}
	if exit != nil {
		return exit.ExitCode(), nil
	}
	return 0, nil
}

func lastLine(text, none string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return none
}
