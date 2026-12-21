package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// VerbsCapability is the experimental client capability, declared at
// initialize, that asks for every command-line verb as a tool of its own.
const VerbsCapability = "crosschat/verbs"

// Verb is one command-line verb served as a tool named for it.
type Verb struct {
	Name, Usage string
	Flags       map[string]bool // flag -> takes a value
	Repeatable  map[string]bool // value flags given more than once
}

// Verbs is the verb list and the function that runs one command line
// (without the program name): its exit code, the text it printed and its
// structured result (nil when the verb has none).
type Verbs struct {
	List []Verb
	Run  func(ctx context.Context, argv []string) (exit int, text string, data any)
}

// verbTool is v's tool: positional words under "args", each flag under its
// own name (a switch boolean, a value string, a repeatable value a list).
func verbTool(v Verb) *mcp.Tool {
	props := map[string]any{"args": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
		"description": "The words after the flags, in order, exactly as on the command line (\"--\" included where the usage shows it)."}}
	for _, f := range sortedFlags(v) {
		switch {
		case v.Repeatable[f]:
			props[f] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "--" + f + ", once per item."}
		case v.Flags[f]:
			props[f] = map[string]any{"type": "string", "description": "--" + f + " VALUE."}
		default:
			props[f] = map[string]any{"type": "boolean", "description": "--" + f + " when true."}
		}
	}
	schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "additionalProperties": false})
	return &mcp.Tool{Name: v.Name, InputSchema: json.RawMessage(schema),
		Description: "Runs the command-line verb `" + v.Name + " " + v.Usage + "`. The result's text is what the command prints (its error line too when it fails); its structured content holds exit, the command's exit code, and result, its structured answer when it has one."}
}

func sortedFlags(v Verb) []string {
	fs := make([]string, 0, len(v.Flags))
	for f := range v.Flags {
		fs = append(fs, f)
	}
	sort.Strings(fs)
	return fs
}

// verbArgv is the command line a verb tool's arguments stand for.
func verbArgv(v Verb, raw json.RawMessage) ([]string, error) {
	var in map[string]json.RawMessage
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("%s: arguments: %w", v.Name, err)
		}
	}
	for k := range in {
		if _, ok := v.Flags[k]; !ok && k != "args" {
			return nil, fmt.Errorf("%s: unknown argument %q", v.Name, k)
		}
	}
	argv := []string{v.Name}
	for _, f := range sortedFlags(v) {
		val, ok := in[f]
		if !ok {
			continue
		}
		switch {
		case v.Repeatable[f]:
			var list []string
			if err := json.Unmarshal(val, &list); err != nil {
				return nil, fmt.Errorf("%s: %s: want a list of strings", v.Name, f)
			}
			for _, s := range list {
				argv = append(argv, "--"+f, s)
			}
		case v.Flags[f]:
			var s string
			if err := json.Unmarshal(val, &s); err != nil {
				return nil, fmt.Errorf("%s: %s: want a string", v.Name, f)
			}
			argv = append(argv, "--"+f, s)
		default:
			var b bool
			if err := json.Unmarshal(val, &b); err != nil {
				return nil, fmt.Errorf("%s: %s: want true or false", v.Name, f)
			}
			if b {
				argv = append(argv, "--"+f)
			}
		}
	}
	if val, ok := in["args"]; ok {
		var words []string
		if err := json.Unmarshal(val, &words); err != nil {
			return nil, fmt.Errorf("%s: args: want a list of strings", v.Name)
		}
		argv = append(argv, words...)
	}
	return argv, nil
}

// verbHandler runs v's command line and reports its exit code.
func verbHandler(verbs Verbs, v Verb) func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		argv, err := verbArgv(v, req.Params.Arguments)
		if err != nil {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}, StructuredContent: map[string]any{"exit": 2}, IsError: true}, nil
		}
		code, text, data := verbs.Run(ctx, argv)
		out := map[string]any{"exit": code}
		if data != nil {
			out["result"] = data
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, StructuredContent: out, IsError: code != 0}, nil
	}
}

// declaresVerbs reports whether the session's client declared VerbsCapability.
func declaresVerbs(s mcp.Session) bool {
	ss, ok := s.(*mcp.ServerSession)
	if !ok {
		return false
	}
	p := ss.InitializeParams()
	if p == nil || p.Capabilities == nil {
		return false
	}
	_, ok = p.Capabilities.Experimental[VerbsCapability]
	return ok
}

// listFor is the tool list a session sees: the model tools, and for a
// client that declared VerbsCapability every verb tool, a verb replacing
// the model tool of its name.
func listFor(s mcp.Session, model, verbs []*mcp.Tool) []*mcp.Tool {
	if !declaresVerbs(s) {
		return model
	}
	out := slices.Clone(verbs)
	for _, t := range model {
		if !slices.ContainsFunc(verbs, func(v *mcp.Tool) bool { return v.Name == t.Name }) {
			out = append(out, t)
		}
	}
	return out
}
