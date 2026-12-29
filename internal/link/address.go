package link

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Address is a chat target after Parse: Link is "" for this machine, Chat the target the owning machine resolves.
type Address struct {
	Link string
	Chat string
}

// IsRemote reports a target on a linked machine.
func (a Address) IsRemote() bool { return a.Link != "" }

// ErrNoChat is a {link}: target with nothing after the colon.
var ErrNoChat = errors.New("no chat after the link name")

// Parse is the one split of a chat target. It is remote only when the text before its first ':' is a
// configured link and a chat follows with no space; every other target (a bare name, a label such as
// `fix: tests`, an unknown prefix) stays local as given. This machine's own self name before a chat is
// that chat, here.
func (c Config) Parse(target string) (Address, error) {
	local := Address{Chat: target}
	prefix, chat, found := strings.Cut(target, ":")
	if !found || strings.Contains(prefix, "/") || ValidateName(prefix) != nil {
		return local, nil
	}
	if first, _ := utf8.DecodeRuneInString(chat); chat != "" && unicode.IsSpace(first) {
		return local, nil
	}
	if _, ok := c.Links[prefix]; ok {
		if chat == "" {
			return local, fmt.Errorf("%s: %w", target, ErrNoChat)
		}
		return Address{Link: prefix, Chat: chat}, nil
	}
	if self, err := c.SelfName(); err == nil && prefix == self && chat != "" {
		return Address{Chat: chat}, nil
	}
	return local, nil
}
