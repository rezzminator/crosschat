package capture

import (
	"encoding/json"
	"fmt"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func init() { RegisterLine("omp", ompLine) }

// ompLineInput is one line the omp extension writes to `crosschat watch`.
type ompLineInput struct {
	Op        string `json:"op"`
	Session   string `json:"session"`
	File      string `json:"file"` // the session's own file, which may not be written yet
	Directory string `json:"directory"`
	Source    string `json:"source"`
	Title     string `json:"title"`
	Renamed   bool   `json:"renamed"` // the title is a person's
	Text      string `json:"text"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
	Answer    string `json:"answer"`
	Error     string `json:"error"`
	Reason    string `json:"reason"`
	Chat      string `json:"chat"` // the pending chat crosschat minted for this process
	For       string `json:"for"`  // waiting: what the session waits for; empty once answered
}

// ompLine maps the extension's lines start, busy, prompt, stop, fail, idle,
// title, waiting and end to an event of host. An ack (the watcher's own)
// records nothing.
func ompLine(line []byte, host proc.Process) (registry.Event, bool, error) {
	var in ompLineInput
	if err := json.Unmarshal(line, &in); err != nil {
		return registry.Event{}, false, fmt.Errorf("decode omp line: %w", err)
	}
	if in.Op == "ack" {
		return registry.Event{}, false, nil
	}
	if in.Session == "" {
		return registry.Event{}, false, fmt.Errorf("omp %q line has no session", in.Op)
	}
	e := registry.Event{Engine: "omp", SessionID: in.Session, Home: engine.OMP{}.Home(), HostPID: host.PID, HostStart: host.Start}
	switch in.Op {
	case "start":
		e.Kind, e.Source, e.Directory, e.TranscriptPath, e.ChatID = registry.Start, in.Source, engine.OMPDirectory(in.Directory), in.File, in.Chat
		e.Name, e.NameSource = engine.OMPTitle(in.Title, in.Renamed)
	case "prompt":
		e.Kind, e.Prompt, e.Model, e.Effort, e.ChatID = registry.Prompt, in.Text, in.Model, in.Effort, in.Chat
	case "busy": // a turn no prompt began: a background job's report
		e.Kind, e.State = registry.Refresh, registry.StateBusy
	case "stop":
		e.Kind, e.Answer = registry.Stop, in.Answer
	case "fail": // the last answer stands
		e.Kind, e.Error = registry.Refresh, in.Error
		if e.Error == "" {
			e.Error = "the turn ended in an error"
		}
	case "idle":
		e.Kind, e.State = registry.Refresh, registry.StateIdle
	case "title":
		e.Kind = registry.Refresh
		e.Name, e.NameSource = engine.OMPTitle(in.Title, in.Renamed)
	case "waiting":
		e.Kind, e.State = registry.Refresh, registry.StateBusy
		if in.For != "" {
			e.State, e.WaitingFor = registry.StateWaiting, in.For
		}
	case "end":
		e.Kind, e.Source = registry.End, in.Reason
	default:
		return registry.Event{}, false, fmt.Errorf("omp line %q is not captured", in.Op)
	}
	return e, true, nil
}
