package transcript

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

// FollowOptions are stream's flags.
type FollowOptions struct {
	Filter    *regexp.Regexp // keep only the lines it matches; nil keeps all
	Margin    int            // lines of context on both sides of a match (grep -C)
	FromStart bool           // replay the transcript before following; default starts at its end
	Raw       bool           // each entry in full, not condensed
	Follow    bool           // keep reading as the transcript grows; false drains it and returns
	Poll      time.Duration  // how often a quiet transcript is read again; default 500 ms
	// Alive is asked whenever the transcript is quiet; a non-nil error ends the
	// follow after the new entries were printed (ErrGone: the chat ended).
	Alive func() error
}

// ErrGone ends a follow whose chat has ended.
var ErrGone = errors.New("the chat has ended")

// Follow prints one line per entry of src to out until ctx is cancelled, Alive
// reports an error or, without Follow, the transcript is drained.
func Follow(ctx context.Context, src Source, o FollowOptions, out io.Writer) error {
	poll := o.Poll
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	next := 0
	if !o.FromStart {
		_, n, err := src.Entries(0)
		if err != nil {
			return err
		}
		next = n
	}
	w := &window{filter: o.Filter, margin: max(o.Margin, 0), out: out}
	emit := func(entries []Entry) error {
		for _, e := range entries {
			line := Condensed(e)
			if o.Raw {
				line = Raw(e)
			}
			if err := w.add(line); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		var entries []Entry
		var err error
		entries, next, err = src.Entries(next)
		if err != nil {
			return err
		}
		if err := emit(entries); err != nil {
			return err
		}
		if !o.Follow {
			return nil
		}
		if len(entries) == 0 && o.Alive != nil {
			if err := o.Alive(); err != nil {
				// Entries written between the last read and the end still count.
				last, _, rerr := src.Entries(next)
				if rerr != nil {
					return rerr
				}
				return errors.Join(emit(last), err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

// window is grep -C over a stream: it holds back the last margin lines so a
// match is preceded by them, keeps printing margin lines after one, and
// separates non-adjacent groups with "--".
type window struct {
	filter    *regexp.Regexp
	margin    int
	out       io.Writer
	before    []string
	after     int
	separated bool
	printed   bool
}

func (w *window) write(line string) error {
	w.printed = true
	if _, err := fmt.Fprintln(w.out, line); err != nil {
		return fmt.Errorf("write stream: %w", err)
	}
	return nil
}

func (w *window) add(line string) error {
	if line == "" {
		return nil
	}
	if w.filter == nil {
		return w.write(line)
	}
	if w.filter.MatchString(line) {
		if w.separated && w.printed {
			if err := w.write("--"); err != nil {
				return err
			}
		}
		for _, held := range w.before {
			if err := w.write(held); err != nil {
				return err
			}
		}
		w.before, w.separated, w.after = nil, false, w.margin
		return w.write(line)
	}
	if w.after > 0 {
		w.after--
		return w.write(line)
	}
	if w.margin > 0 {
		w.before = append(w.before, line)
		if len(w.before) > w.margin {
			w.before = w.before[1:]
			w.separated = true
		}
	}
	return nil
}
