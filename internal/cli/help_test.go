package cli

import (
	"strings"
	"testing"
)

func TestHelpForEveryCommand(t *testing.T) {
	for _, v := range verbs() {
		var page string
		for _, args := range [][]string{{v.name, "--help"}, {v.name, "-h"}, {"help", v.name}} {
			code, out, diagnostic := runCLI(t, "", args...)
			heading, body, _ := strings.Cut(out, "\n")
			if code != 0 || diagnostic != "" || !strings.HasPrefix(heading, "usage: crosschat "+v.name) || strings.TrimSpace(body) == "" || (page != "" && out != page) {
				t.Errorf("%q: exit %d, stdout %q, stderr %q", args, code, out, diagnostic)
			}
			page = out
		}
	}
}

func TestHelpBeforeRoutingAndOnlyInFlagPositions(t *testing.T) {
	dir := linked(t)
	for _, args := range [][]string{
		{"ls", "--help"}, {"call", "devbox:review", "hello", "--help"},
		{"call", "absent:review", "--help"}, {"call", "--to", "a,b", "hello", "-h"},
		{"schedule", "set", "--help"}, {"help", "schedule", "set"}, {"link", "add", "--help"},
		{"new", "--first", "--help", "-h"}, {"reload", "--chat=absent:review", "--help"},
	} {
		if code, out, diagnostic := runCLI(t, "", args...); code != 0 || !strings.HasPrefix(out, "usage: crosschat ") || diagnostic != "" {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", args, code, out, diagnostic)
		}
	}
	for _, args := range [][]string{
		{"call", "--", "--help"}, {"call", "--then", "-h"}, {"call", "--then=--help"},
		{"ask", "--", "-h"}, {"help", "unknown"}, {"help", "link", "unknown"}, {"help", "link", "add ls"},
	} {
		if code, out, diagnostic := runCLI(t, "", args...); code != 2 || out != "" || diagnostic == "" {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", args, code, out, diagnostic)
		}
	}
	if got := sshLog(dir); got != "" {
		t.Errorf("help contacted a link: %s", got)
	}
}
