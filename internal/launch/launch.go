// Package launch is how a chat's engine process starts, as the caller of new,
// branch or reload fixed it, stored whole in the chat's launch column.
//
//   - Spec, Decode, Encode: this file.
package launch

import (
	"encoding/json"
	"fmt"
	"slices"
)

// Spec is what the caller of new, branch or reload fixed about how the chat's engine process starts.
type Spec struct {
	Bin  string            `json:"bin,omitempty"`  // the engine binary; "" = the engine's name on PATH
	Args []string          `json:"args,omitempty"` // extra engine arguments, appended after crosschat's own
	Env  map[string]string `json:"env,omitempty"`  // extra environment; a home passed as --home lands here under the engine's own variable
	Dir  string            `json:"dir,omitempty"`
	// First is engine arguments of the chat's first start alone, after Args; one that names a session takes the place
	// of the new one crosschat would name. It is never stored: a later start resumes what the first one began.
	First []string `json:"-"`
}

// EngineArgs is the caller's arguments of this start: Args, then First.
func (s Spec) EngineArgs() []string { return slices.Concat(s.Args, s.First) }

// Decode reads a stored spec; "" is the empty spec.
func Decode(raw string) (Spec, error) {
	var s Spec
	if raw == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return Spec{}, fmt.Errorf("launch spec: %w", err)
	}
	return s, nil
}

// Encode is the stored form of s.
func (s Spec) Encode() string {
	raw, err := json.Marshal(s)
	if err != nil { // a struct of strings always marshals
		panic(err)
	}
	return string(raw)
}

// BinOr is the engine binary: Bin, else name (looked up on PATH).
func (s Spec) BinOr(name string) string {
	if s.Bin != "" {
		return s.Bin
	}
	return name
}
