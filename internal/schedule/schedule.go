// Package schedule reads the interval and time grammar of `crosschat
// schedule`: weekly, <N>d or a Go duration; HH:MM, YYYY-MM-DD HH:MM or RFC 3339.
package schedule

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Min is the shortest interval or delay a schedule takes.
const Min = time.Second

const (
	day           = 24 * time.Hour
	acceptedUse   = "weekly, <N>d, or a Go duration like 90m, minimum 1s"
	acceptedTimes = "HH:MM (its next occurrence), YYYY-MM-DD HH:MM, or RFC 3339, at least 1s ahead"
)

// dateLayouts are the dated forms ParseAt reads, in local time unless the form carries its own zone.
var dateLayouts = []string{"2006-01-02 15:04", "2006-01-02T15:04", time.RFC3339}

// ParseInterval reads a recurrence or delay: "weekly", "<N>d" (a positive
// whole number of days) or a Go duration, never shorter than Min.
func ParseInterval(text string) (time.Duration, error) {
	cleaned := strings.ToLower(strings.TrimSpace(text))
	invalid := func(cause error) error {
		if cause == nil {
			return fmt.Errorf("invalid interval %q: use %s", text, acceptedUse)
		}
		return fmt.Errorf("invalid interval %q (%w): use %s", text, cause, acceptedUse)
	}
	var d time.Duration
	switch days, isDays := strings.CutSuffix(cleaned, "d"); {
	case cleaned == "weekly":
		d = 7 * day
	case isDays && days != "" && strings.Trim(days, "0123456789") == "":
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil || n <= 0 || n > math.MaxInt64/int64(day) {
			return 0, invalid(err)
		}
		d = time.Duration(n) * day
	default:
		parsed, err := time.ParseDuration(cleaned)
		if err != nil || parsed < 0 {
			return 0, invalid(err)
		}
		d = parsed
	}
	if d < Min {
		return 0, fmt.Errorf("interval %q is too short: minimum 1s", text)
	}
	return d, nil
}

// ParseAt reads a one-time fire time relative to now: "HH:MM" is its next
// occurrence (today, or tomorrow once today's has passed), a dated form that
// moment; never less than Min ahead.
func ParseAt(text string, now time.Time) (time.Time, error) {
	cleaned := strings.TrimSpace(text)
	var at time.Time
	if clock, err := time.ParseInLocation("15:04", cleaned, now.Location()); err == nil {
		at = time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
		if at.Sub(now) < Min {
			at = at.AddDate(0, 0, 1)
		}
		return at, nil
	}
	for _, layout := range dateLayouts {
		if moment, err := time.ParseInLocation(layout, cleaned, now.Location()); err == nil {
			if moment.Sub(now) < Min {
				return time.Time{}, fmt.Errorf("time %q is less than 1s from now", text)
			}
			return moment, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q: use %s", text, acceptedTimes)
}

// Format renders an interval the way ParseInterval reads it: whole days as
// "<N>d", anything else as a Go duration.
func Format(d time.Duration) string {
	if d > 0 && d%day == 0 {
		return strconv.FormatInt(int64(d/day), 10) + "d"
	}
	return d.String()
}
