package capture

import (
	"cmp"
	"encoding/json"
	"fmt"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func init() { hookMappers["claude"] = claudeHook }

// claudeHookInput is the part of Claude Code's hook stdin crosschat reads.
type claudeHookInput struct {
	SessionID            string `json:"session_id"`
	HookEventName        string `json:"hook_event_name"`
	Source               string `json:"source"`
	Reason               string `json:"reason"`
	Cwd                  string `json:"cwd"`
	TranscriptPath       string `json:"transcript_path"`
	Model                string `json:"model"`
	SessionTitle         string `json:"session_title"`
	Prompt               string `json:"prompt"`
	LastAssistantMessage string `json:"last_assistant_message"`
	StopHookActive       bool   `json:"stop_hook_active"`
	Effort               struct {
		Level string `json:"level"`
	} `json:"effort"`
	AgentID string `json:"agent_id"`
	Error   string `json:"error"`
}

// claudeHook maps SessionStart, UserPromptSubmit, Stop, StopFailure (a turn
// that ended in an error) and SessionEnd. A
// sub-agent's call (agent_id set) and the SessionEnd a /clear sends before
// its SessionStart record nothing. The host's sessions file, when readable,
// adds the socket and, for this session, the engine's name.
//
// Claude Code (2.1.358) ignores what a StopFailure hook answers, and drops the
// ninth block in a row of its Stop hooks, any plugin's: both are Unheard, the
// second from the first turn a block started (stop_hook_active), since no hook
// is told the count.
func claudeHook(input []byte, ancestors []proc.Process) (HookInput, error) {
	var in claudeHookInput
	if err := json.Unmarshal(input, &in); err != nil {
		return HookInput{}, fmt.Errorf("decode claude hook input: %w", err)
	}
	if in.AgentID != "" {
		return HookInput{}, nil
	}
	if in.SessionID == "" {
		return HookInput{}, fmt.Errorf("claude %s hook input has no session_id", in.HookEventName)
	}
	e := registry.Event{Engine: "claude", SessionID: in.SessionID}
	switch in.HookEventName {
	case "SessionStart":
		e.Kind, e.Source, e.Directory, e.TranscriptPath, e.Model = registry.Start, in.Source, in.Cwd, in.TranscriptPath, in.Model
		if in.SessionTitle != "" {
			e.Name, e.NameSource = in.SessionTitle, "user"
		}
	case "UserPromptSubmit":
		e.Kind, e.Prompt, e.Directory, e.TranscriptPath = registry.Prompt, in.Prompt, in.Cwd, in.TranscriptPath
	case "Stop":
		e.Kind, e.Answer, e.Model, e.Effort = registry.Stop, in.LastAssistantMessage, in.Model, in.Effort.Level
	case "StopFailure":
		e.Kind, e.Error, e.Model = registry.Stop, in.Error, in.Model
		switch {
		case e.Error == "":
			e.Error = cmp.Or(in.LastAssistantMessage, "the turn ended in an error")
		case in.LastAssistantMessage != "": // the server's own words beside Claude's code for them
			e.Error += ": " + in.LastAssistantMessage
		}
	case "SessionEnd":
		if in.Reason == "clear" {
			return HookInput{}, nil
		}
		e.Kind, e.Source = registry.End, in.Reason
	default:
		return HookInput{}, fmt.Errorf("claude hook %q is not captured", in.HookEventName)
	}
	claude := engine.Claude{}
	e.Home = claude.Home()
	host, err := claude.Host(ancestors, e.Home)
	if err != nil {
		return HookInput{}, err
	}
	e.HostPID, e.HostStart = host.PID, host.Start
	if s, err := engine.ReadClaudeSession(e.Home, host.PID); err == nil {
		e.Wake = s.MessagingSocketPath
		if name, source := engine.ClaudeName(s); e.Name == "" && name != "" && s.SessionID == in.SessionID {
			e.Name, e.NameSource = name, source
		}
	}
	unheard := in.HookEventName == "StopFailure" || in.StopHookActive
	return HookInput{Event: e, HookEvent: in.HookEventName, Record: true, Unheard: unheard}, nil
}
