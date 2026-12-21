package capture

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func init() { hookMappers["codex"] = codexHook }

// codexMetaLimit bounds the first transcript line read: the session_meta line
// carries the base instructions.
const codexMetaLimit = 4 << 20

// codexHookInput is the part of Codex's hook stdin crosschat reads.
type codexHookInput struct {
	SessionID            string `json:"session_id"`
	HookEventName        string `json:"hook_event_name"`
	Source               string `json:"source"`
	Reason               string `json:"reason"`
	Cwd                  string `json:"cwd"`
	TranscriptPath       string `json:"transcript_path"`
	Model                string `json:"model"`
	Prompt               string `json:"prompt"`
	LastAssistantMessage string `json:"last_assistant_message"`
}

// codexSubagent reports whether the transcript's first line is a session_meta
// whose payload.source is a JSON object (a sub-agent thread). A transcript
// that cannot be read is not a sub-agent: a failure to look records the event.
func codexSubagent(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	line, err := bufio.NewReader(io.LimitReader(f, codexMetaLimit)).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return false
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			Source json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &meta) != nil || meta.Type != "session_meta" {
		return false
	}
	src := meta.Payload.Source
	return len(src) > 0 && src[0] == '{'
}

// codexHook maps SessionStart, UserPromptSubmit, Stop, PermissionRequest (the
// chat waits on a permission) and SessionEnd; a
// sub-agent thread's call records nothing.
func codexHook(input []byte, ancestors []proc.Process) (HookInput, error) {
	var in codexHookInput
	if err := json.Unmarshal(input, &in); err != nil {
		return HookInput{}, fmt.Errorf("decode codex hook input: %w", err)
	}
	if in.SessionID == "" {
		return HookInput{}, fmt.Errorf("codex %s hook input has no session_id", in.HookEventName)
	}
	e := registry.Event{Engine: "codex", SessionID: in.SessionID}
	switch in.HookEventName {
	case "SessionStart":
		e.Kind, e.Source, e.Directory, e.TranscriptPath, e.Model = registry.Start, in.Source, in.Cwd, in.TranscriptPath, in.Model
	case "UserPromptSubmit":
		e.Kind, e.Prompt, e.Model, e.Directory, e.TranscriptPath = registry.Prompt, in.Prompt, in.Model, in.Cwd, in.TranscriptPath
	case "Stop":
		e.Kind, e.Answer, e.Model = registry.Stop, in.LastAssistantMessage, in.Model
	case "PermissionRequest":
		// The next Stop or prompt clears the wait (rule 10); the hook prints nothing.
		e.Kind, e.State, e.WaitingFor = registry.Refresh, registry.StateWaiting, "permission"
	case "SessionEnd":
		e.Kind, e.Source = registry.End, in.Reason
	default:
		return HookInput{}, fmt.Errorf("codex hook %q is not captured", in.HookEventName)
	}
	if in.TranscriptPath != "" && codexSubagent(in.TranscriptPath) {
		return HookInput{}, nil
	}
	codex := engine.Codex{}
	e.Home = codex.Home()
	host, err := codex.Host(ancestors, e.Home)
	if err != nil {
		return HookInput{}, err
	}
	e.HostPID, e.HostStart = host.PID, host.Start
	return HookInput{Event: e, HookEvent: in.HookEventName, Record: true}, nil
}
