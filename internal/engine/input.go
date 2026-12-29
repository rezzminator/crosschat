package engine

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rezzminator/crosschat/internal/terminal"
)

// Composer is an engine whose screen shows what its input holds: a draft, or
// the suggestion it draws in an empty one. shown is false when the screen
// shows no input (a dialog, a pager).
type Composer interface {
	Input(screen string) (text string, shown bool)
}

// inputTail is how many of the screen's last lines are read for the input.
const inputTail = 60

// look is what InputFree last found in a pane whose input was not empty.
type look struct {
	text  string
	draft bool
}

var looks sync.Map // terminal.Ref -> look

// ErrInputHeld is a chat whose input is not free: what is typed would join the draft a person left there.
var ErrInputHeld = errors.New("the chat's input holds a draft, or its screen shows no input; what is to be typed waits until it is free")

// Wait for a typed character to show.
var (
	echoWait = time.Second
	echoPoll = 50 * time.Millisecond
)

func readInput(ctx context.Context, composer Composer, b terminal.Backend, ref terminal.Ref) (text string, shown bool, err error) {
	screen, err := b.Capture(ctx, ref, inputTail)
	if err != nil {
		return "", false, err
	}
	text, shown = composer.Input(screen)
	return text, shown, nil
}

// InputShown reports whether the pane shows an input at all: an engine that
// is still starting, or holds a dialog, shows none. An engine that is no
// Composer is taken to show one.
func InputShown(ctx context.Context, eng Engine, b terminal.Backend, ref terminal.Ref) (bool, error) {
	composer, ok := eng.(Composer)
	if !ok {
		return true, nil
	}
	_, shown, err := readInput(ctx, composer, b, ref)
	return shown, err
}

// InputFree reports whether text typed into the pane of an idle chat of eng
// is a prompt of its own. A draft and a suggestion read alike, so text that
// stood still between two calls is told apart once: a typed character
// replaces a suggestion and joins a draft; it is taken back either way. An
// engine that is no Composer is taken to be free.
func InputFree(ctx context.Context, eng Engine, b terminal.Backend, ref terminal.Ref) (bool, error) {
	composer, ok := eng.(Composer)
	if !ok {
		return true, nil
	}
	read := func() (string, bool, error) { return readInput(ctx, composer, b, ref) }
	text, shown, err := read()
	if err != nil || !shown || text == "" {
		looks.Delete(ref)
		return err == nil && shown, err
	}
	seen, _ := looks.Swap(ref, look{text: text})
	if was, _ := seen.(look); was.text != text {
		return false, nil
	} else if was.draft {
		looks.Store(ref, was)
		return false, nil
	}
	// A send that errs may have landed: the screen says whether it did.
	sent := b.Keys(ctx, ref, []string{"/"}, true, 0)
	now := text
	for deadline := time.Now().Add(echoWait); err == nil && now == text && time.Now().Before(deadline); time.Sleep(echoPoll) {
		now, _, err = read()
	}
	if sent != nil && !probed(text, now) {
		return false, sent
	}
	// The "/" must not stay in a person's input, a cancelled ctx or not.
	back := context.WithoutCancel(ctx)
	if kerr := b.Keys(back, ref, []string{"BSpace"}, false, 0); kerr != nil {
		if left, _, rerr := readInput(back, composer, b, ref); rerr == nil && probed(text, left) {
			kerr = errors.Join(kerr, b.Keys(back, ref, []string{"BSpace"}, false, 0))
		}
		err = errors.Join(err, kerr)
	}
	if err = errors.Join(sent, err); err != nil {
		return false, err
	}
	if now == text { // not shown within echoWait: it may be either, so the next call asks again
		return false, nil
	}
	if now != "/" {
		looks.Store(ref, look{text: text, draft: true})
		return false, nil
	}
	looks.Delete(ref)
	return true, nil
}

// TypeInput types text into the pane of an idle chat of eng as one prompt,
// once its input is free: ErrInputHeld until then.
func TypeInput(ctx context.Context, eng Engine, b terminal.Backend, ref terminal.Ref, text string) error {
	free, err := InputFree(ctx, eng, b, ref)
	if err != nil {
		return err
	}
	if !free {
		return ErrInputHeld
	}
	return b.Prompt(ctx, ref, text)
}

// probed reports whether now is text with the typed "/" in it: the "/" alone
// where text was a suggestion, else one "/" added to a draft.
func probed(text, now string) bool {
	if now == "/" && text != "/" {
		return true
	}
	for i := range len(now) {
		if now[i] == '/' && now[:i]+now[i+1:] == text {
			return true
		}
	}
	return false
}

// boxed is the text between the line that starts with prompt and the first
// later line end accepts, from the last such line that before accepts.
func boxed(screen, prompt string, before, end func(string) bool) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(screen, "\u00a0", " "), "\n")
	for i := len(lines) - 1; i > 0; i-- {
		if !strings.HasPrefix(lines[i], prompt) || !before(lines[i-1]) {
			continue
		}
		for j := i + 1; j <= len(lines); j++ {
			if j == len(lines) || end(lines[j]) {
				text := strings.TrimPrefix(strings.Join(lines[i:j], "\n"), prompt)
				return strings.TrimSpace(text), true
			}
		}
	}
	return "", false
}

// Holder is an engine that reads, off its screen, the question holding a chat
// before it takes any prompt: folder trust, a permission, a sign-in.
type Holder interface {
	Dialog(screen string) (string, bool)
}

// dialogLines bounds the dialog text handed on.
const dialogLines = 20

var numbered = regexp.MustCompile(`^\s*\d+\.\s`)

// choosing reports whether screen shows a numbered list with mark on one of at
// least two of its lines.
func choosing(screen, mark string) bool {
	selected, options := false, 0
	for _, line := range strings.Split(screen, "\n") {
		rest, on := strings.CutPrefix(strings.TrimLeft(line, " "), mark+" ")
		if numbered.MatchString(rest) {
			options++
			selected = selected || on
		}
	}
	return selected && options >= 2
}

// dialogText is the screen's dialog: its non-blank lines after the last rule.
func dialogText(screen string) string {
	var out []string
	for _, line := range strings.Split(screen, "\n") {
		switch line = strings.TrimSpace(line); {
		case strings.HasPrefix(line, "───"):
			out = nil
		case line != "":
			out = append(out, line)
		}
	}
	return strings.Join(out[max(0, len(out)-dialogLines):], "\n")
}

func saysAny(screen string, phrases ...string) bool {
	return slices.ContainsFunc(phrases, func(p string) bool { return strings.Contains(screen, p) })
}
