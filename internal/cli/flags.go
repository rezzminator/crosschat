package cli

import (
	"fmt"
	"strings"
)

// command is one parsed command line: positional arguments in order and
// flags by name ("" value for a switch). A repeatable flag's every value
// is in multi, its last in flags. rest is the positional arguments after
// `--` (nil when there was none).
type command struct {
	positional []string
	flags      map[string]string
	multi      map[string][]string
	rest       []string
}

// repeatable are the flags a command line may give more than once.
var repeatable = map[string]bool{"env": true, "first": true, "then": true, "also-home": true, "session": true}

func (c command) has(name string) bool { _, ok := c.flags[name]; return ok }

// parse reads args against known (flag name -> takes a value). Flags may sit
// anywhere; `--name=value` and `--name value` both work; `--` ends flags.
// Hand-written: the standard flag package stops at the first positional.
func parse(args []string, known map[string]bool) (command, error) {
	c := command{flags: map[string]string{}, multi: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			c.rest = append([]string{}, args[i+1:]...)
			c.positional = append(c.positional, c.rest...)
			break
		}
		if !strings.HasPrefix(a, "--") || a == "-" {
			c.positional = append(c.positional, a)
			continue
		}
		name, value, inline := strings.Cut(a[2:], "=")
		takes, ok := known[name]
		if !ok {
			return command{}, fmt.Errorf("unknown flag --%s", name)
		}
		if _, dup := c.flags[name]; dup && !repeatable[name] {
			return command{}, fmt.Errorf("--%s given twice", name)
		}
		switch {
		case !takes && inline:
			return command{}, fmt.Errorf("--%s takes no value", name)
		case takes && !inline:
			if i+1 >= len(args) {
				return command{}, fmt.Errorf("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		c.flags[name] = value
		if repeatable[name] {
			c.multi[name] = append(c.multi[name], value)
		}
	}
	return c, nil
}
