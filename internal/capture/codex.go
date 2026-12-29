package capture

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
	"github.com/rezzminator/crosschat/internal/transcript"
)

func init() { hookMappers["codex"] = codexHook }

// codexHookInput is the part of Codex's hook stdin crosschat reads.
type codexHookInput struct {
	SessionID            string  `json:"session_id"`
	HookEventName        string  `json:"hook_event_name"`
	Source               string  `json:"source"`
	Reason               string  `json:"reason"`
	Cwd                  string  `json:"cwd"`
	TranscriptPath       *string `json:"transcript_path"` // null: Codex keeps no rollout of the thread
	Model                string  `json:"model"`
	Prompt               string  `json:"prompt"`
	LastAssistantMessage string  `json:"last_assistant_message"`
}

// codexSubagent reports whether the transcript is a sub-agent thread's. A
// transcript that cannot be read is not: a failure to look records the event.
func codexSubagent(path string) bool {
	meta, err := transcript.ReadCodexMeta(path)
	return err == nil && meta.SubAgent
}

// codexExecEphemeral reports a `codex exec --ephemeral` process (`e` is exec's alias).
func codexExecEphemeral(args []string) bool {
	return slices.Contains(args, "--ephemeral") && (slices.Contains(args, "exec") || slices.Contains(args, "e"))
}

// codexHook maps SessionStart, UserPromptSubmit, Stop, PermissionRequest (the
// chat waits on a permission) and SessionEnd; a
// sub-agent thread's call records nothing. Nor does that of a thread Codex
// keeps no rollout of: it runs one beside the chat in the chat's own process,
// to consolidate its memories or for a side conversation, and such a thread's
// events would take the chat's place. Only `codex exec --ephemeral` is itself
// such a thread.
func codexHook(input []byte, ancestors []proc.Process) (HookInput, error) {
	var path string
	in := codexHookInput{TranscriptPath: &path}
	if err := json.Unmarshal(input, &in); err != nil {
		return HookInput{}, fmt.Errorf("decode codex hook input: %w", err)
	}
	if in.SessionID == "" {
		return HookInput{}, fmt.Errorf("codex %s hook input has no session_id", in.HookEventName)
	}
	kept := in.TranscriptPath != nil
	if kept {
		path = *in.TranscriptPath
	}
	e := registry.Event{Engine: "codex", SessionID: in.SessionID}
	switch in.HookEventName {
	case "SessionStart":
		e.Kind, e.Source, e.Directory, e.TranscriptPath, e.Model = registry.Start, in.Source, in.Cwd, path, in.Model
	case "UserPromptSubmit":
		e.Kind, e.Prompt, e.Model, e.Directory, e.TranscriptPath = registry.Prompt, in.Prompt, in.Model, in.Cwd, path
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
	if path != "" && codexSubagent(path) {
		return HookInput{}, nil
	}
	codex := engine.Codex{}
	e.Home = codex.Home()
	host, err := codex.Host(ancestors, e.Home)
	if err != nil {
		return HookInput{}, err
	}
	if !kept && !codexExecEphemeral(host.Args) {
		return HookInput{}, nil
	}
	if !codex.SharedServer(host) { // else adopt.Scan finds the screen's own process
		e.HostPID, e.HostStart = host.PID, host.Start
	}
	return HookInput{Event: e, HookEvent: in.HookEventName, Record: true}, nil
}
