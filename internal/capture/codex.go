package capture

import (
	"encoding/json"
	"fmt"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

func init() { hookMappers["codex"] = codexHook }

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

// codexSubagent reports whether the transcript is a sub-agent thread's. A
// transcript that cannot be read is not: a failure to look records the event.
func codexSubagent(path string) bool {
	meta, err := transcript.ReadCodexMeta(path)
	return err == nil && meta.SubAgent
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
	if !codex.SharedServer(host) { // else adopt.Scan finds the screen's own process
		e.HostPID, e.HostStart = host.PID, host.Start
	}
	return HookInput{Event: e, HookEvent: in.HookEventName, Record: true}, nil
}
