package schedule

import (
	"os"
	"testing"
	"time"

	"github.com/rezzminator/crosschat/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

func TestParseInterval(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
		err  string
	}{
		{"weekly", 7 * 24 * time.Hour, ""},
		{" Weekly ", 7 * 24 * time.Hour, ""},
		{"3d", 72 * time.Hour, ""},
		{"90m", 90 * time.Minute, ""},
		{"1s", time.Second, ""},
		{"999ms", 0, `interval "999ms" is too short: minimum 1s`},
		{"0d", 0, `invalid interval "0d": use weekly, <N>d, or a Go duration like 90m, minimum 1s`},
		{"-5m", 0, `invalid interval "-5m": use weekly, <N>d, or a Go duration like 90m, minimum 1s`},
		{"soon", 0, `invalid interval "soon" (time: invalid duration "soon"): use weekly, <N>d, or a Go duration like 90m, minimum 1s`},
	} {
		got, err := ParseInterval(tc.in)
		if got != tc.want || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("ParseInterval(%q) = %v, %v; want %v, %q", tc.in, got, err, tc.want, tc.err)
		}
	}
}

func TestParseAt(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in   string
		want time.Time
		err  string
	}{
		{"11:30", time.Date(2026, 12, 21, 11, 30, 0, 0, time.UTC), ""},
		{"09:00", time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC), ""},
		{"10:00", time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC), ""},
		{"2026-12-25 08:15", time.Date(2026, 12, 25, 8, 15, 0, 0, time.UTC), ""},
		{"2026-12-25T08:15:00+02:00", time.Date(2026, 12, 25, 6, 15, 0, 0, time.UTC), ""},
		{"2026-12-21 09:59", time.Time{}, `time "2026-12-21 09:59" is less than 1s from now`},
		{"tomorrow", time.Time{}, `invalid time "tomorrow": use HH:MM (its next occurrence), YYYY-MM-DD HH:MM, or RFC 3339, at least 1s ahead`},
	} {
		got, err := ParseAt(tc.in, now)
		if !got.Equal(tc.want) || (err == nil) != (tc.err == "") || (err != nil && err.Error() != tc.err) {
			t.Errorf("ParseAt(%q) = %v, %v; want %v, %q", tc.in, got, err, tc.want, tc.err)
		}
	}
}

func TestFormat(t *testing.T) {
	for in, want := range map[time.Duration]string{72 * time.Hour: "3d", 90 * time.Minute: "1h30m0s", 24*time.Hour + time.Second: "24h0m1s"} {
		if got := Format(in); got != want {
			t.Errorf("Format(%v) = %q; want %q", in, got, want)
		}
	}
}
