package capture

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/proc"
	"github.com/rezzminator/crosschat/internal/registry"
)

func init() { RegisterLine("opencode", opencodeLine) }

// placeholderTitle starts the title OpenCode gives a session before it
// names it.
const placeholderTitle = "New session - "

// opencodeLineInput is one line the OpenCode plugin writes to `crosschat watch`.
type opencodeLineInput struct {
	Op        string `json:"op"`
	Session   string `json:"session"`
	Directory string `json:"directory"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	Model     string `json:"model"`
	Answer    string `json:"answer"`
	Reason    string `json:"reason"`
	Chat      string `json:"chat"` // the pending chat crosschat minted for this process
	For       string `json:"for"`  // waiting: what the session waits for; empty once answered
}

// opencodeLine maps the plugin lines start, prompt, stop, title, waiting and end to an
// event of host. An ack (the watcher's own) records nothing.
func opencodeLine(line []byte, host proc.Process) (registry.Event, bool, error) {
	var in opencodeLineInput
	if err := json.Unmarshal(line, &in); err != nil {
		return registry.Event{}, false, fmt.Errorf("decode opencode line: %w", err)
	}
	if in.Op == "ack" {
		return registry.Event{}, false, nil
	}
	if in.Session == "" {
		return registry.Event{}, false, fmt.Errorf("opencode %q line has no session", in.Op)
	}
	e := registry.Event{Engine: "opencode", SessionID: in.Session, Home: engine.OpenCode{}.Home(), HostPID: host.PID, HostStart: host.Start}
	switch in.Op {
	case "start":
		e.Kind, e.Source, e.Directory, e.ChatID = registry.Start, "startup", in.Directory, in.Chat
		e.Name, e.NameSource = opencodeName(in.Title)
	case "prompt":
		e.Kind, e.Prompt, e.Model, e.ChatID = registry.Prompt, in.Text, in.Model, in.Chat
	case "stop":
		e.Kind, e.Answer = registry.Stop, in.Answer
	case "title":
		e.Kind = registry.Refresh
		e.Name, e.NameSource = opencodeName(in.Title)
	case "waiting":
		e.Kind, e.State, e.WaitingFor = registry.Refresh, registry.StateBusy, ""
		if in.For != "" {
			e.State, e.WaitingFor = registry.StateWaiting, in.For
		}
	case "end":
		e.Kind, e.Source = registry.End, in.Reason
	default:
		return registry.Event{}, false, fmt.Errorf("opencode line %q is not captured", in.Op)
	}
	return e, true, nil
}

// opencodeName is a session title as a name: source auto while OpenCode's
// placeholder title holds, else engine; no title is no name.
func opencodeName(title string) (name, source string) {
	switch {
	case title == "":
		return "", ""
	case strings.HasPrefix(title, placeholderTitle):
		return title, "auto"
	}
	return title, "engine"
}
