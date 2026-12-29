package terminal

import (
	"fmt"
	"strings"
)

// herdrNames are tmux's key names as Herdr spells them.
var herdrNames = map[string]string{
	"enter": "Enter", "escape": "Escape", "space": "Space", "tab": "Tab", "btab": "shift+Tab", "bspace": "backspace",
	"up": "Up", "down": "Down", "left": "Left", "right": "Right",
	"f1": "F1", "f2": "F2", "f3": "F3", "f4": "F4", "f5": "F5", "f6": "F6", "f7": "F7", "f8": "F8", "f9": "F9", "f10": "F10", "f11": "F11", "f12": "F12",
}

// herdrRaw are the keys Herdr has no name for, as xterm sends them: the
// parameter before a modifier, then the final byte.
var herdrRaw = map[string][2]string{
	"home": {"1", "H"}, "end": {"1", "F"},
	"ic": {"2", "~"}, "insert": {"2", "~"}, "dc": {"3", "~"}, "delete": {"3", "~"},
	"ppage": {"5", "~"}, "pageup": {"5", "~"}, "pgup": {"5", "~"},
	"npage": {"6", "~"}, "pagedown": {"6", "~"}, "pgdn": {"6", "~"},
}

// herdrKey is one key in tmux's spelling (Enter, C-c, M-Up, any other string
// typed as text) as the pane.send_keys name, or the pane.send_text text, that does the same.
func herdrKey(key string) (name, text string) {
	ctrl, alt, shift, base := false, false, false, key
	for len(base) > 2 && base[1] == '-' {
		switch base[0] {
		case 'C', 'c':
			ctrl = true
		case 'M', 'm':
			alt = true
		case 'S', 's':
			shift = true
		default:
			return "", key
		}
		base = base[2:]
	}
	if raw, ok := herdrRaw[strings.ToLower(base)]; ok {
		return "", rawKey(raw, ctrl, alt, shift)
	}
	named, ok := herdrNames[strings.ToLower(base)]
	switch {
	case ok:
		base = named
	case base == key || len([]rune(base)) != 1:
		return "", key // no key's name: tmux types it as text too
	}
	if ctrl {
		name += "ctrl+"
	}
	if alt {
		name += "alt+"
	}
	if shift {
		name += "shift+"
	}
	return name + base, ""
}

func rawKey(raw [2]string, ctrl, alt, shift bool) string {
	mod := 1
	for _, m := range []struct {
		on  bool
		bit int
	}{{shift, 1}, {alt, 2}, {ctrl, 4}} {
		if m.on {
			mod += m.bit
		}
	}
	switch {
	case mod > 1:
		return fmt.Sprintf("\x1b[%s;%d%s", raw[0], mod, raw[1])
	case raw[1] == "~":
		return "\x1b[" + raw[0] + "~"
	}
	return "\x1b[" + raw[1]
}

// promptText is text as a prompt may hold it: line breaks as LF, and no other
// control character, which would act as a key or end the paste early.
func promptText(text string) string {
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, strings.ReplaceAll(text, "\r\n", "\n"))
}
