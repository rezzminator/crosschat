// Package oneshot is one model call that leaves no chat behind: the engine's
// own non-interactive mode, told by CROSSCHAT_OFF=1 to record and serve
// nothing, so its hooks and plugin never register a chat for it.
package oneshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Engines oneshot can run, with the models status defaults to.
const (
	DefaultEngine = "claude"
	DefaultModel  = "haiku"
)

// Run asks engine ("claude" or "codex") model (empty: the engine's own
// default) prompt and returns its answer. The prompt goes in on stdin, so its
// size is no argument-length limit.
func Run(ctx context.Context, engine, model, prompt string) (string, error) {
	var argv []string
	var parse func([]byte) (string, error)
	switch engine {
	case "claude":
		argv = []string{"claude", "-p", "--no-session-persistence", "--output-format", "json"}
		if model != "" {
			argv = append(argv, "--model", model)
		}
		parse = claudeAnswer
	case "codex":
		// The scratch folder is no repository: codex exec refuses to run in one without this.
		argv = []string{"codex", "exec", "--ephemeral", "--json", "--skip-git-repo-check"}
		if model != "" {
			argv = append(argv, "-m", model)
		}
		parse = codexAnswer
	default:
		return "", fmt.Errorf("oneshot: engine %q is not claude or codex", engine)
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("oneshot: the prompt is empty")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "CROSSCHAT_OFF=1")
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("oneshot: %s: %w: %s", argv[0], err, lastLine(stderr.String(), stdout.String()))
	}
	answer, err := parse(stdout.Bytes())
	if err != nil {
		return "", fmt.Errorf("oneshot: %s: %w", argv[0], err)
	}
	return answer, nil
}

// claudeAnswer reads `claude -p --output-format json`: one object, its result.
func claudeAnswer(out []byte) (string, error) {
	var r struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &r); err != nil {
		return "", fmt.Errorf("result is not JSON: %w", err)
	}
	if r.IsError {
		return "", fmt.Errorf("the call ended in an error: %s", r.Result)
	}
	return r.Result, nil
}

// codexAnswer reads `codex exec --json`: JSON lines, the last agent_message item is the answer.
func codexAnswer(out []byte) (string, error) {
	answer, found := "", false
	for _, line := range bytes.Split(out, []byte("\n")) {
		var ev struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Message string `json:"message"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "item.completed" && ev.Item.Type == "agent_message":
			answer, found = ev.Item.Text, true
		case ev.Type == "error" && ev.Message != "":
			return "", fmt.Errorf("the call ended in an error: %s", ev.Message)
		}
	}
	if !found {
		return "", errors.New("no agent_message in its output")
	}
	return answer, nil
}

// lastLine is the last non-empty line of the first text that has one.
func lastLine(texts ...string) string {
	for _, t := range texts {
		lines := strings.Split(strings.TrimSpace(t), "\n")
		if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
			return l
		}
	}
	return "no output"
}
