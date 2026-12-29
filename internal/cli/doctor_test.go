package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// The plugin doctor contract: --since taken, exit 0 once it ran, one line per check.
func TestDoctorTakesSince(t *testing.T) {
	grammar := regexp.MustCompile(`^(ok|WARN|FAIL) [a-z0-9][a-z0-9.-]*: .+$`)
	for _, row := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"doctor", "--since", "2026-11-30T12:00:00Z"}, 0, ""},
		{[]string{"doctor", "--since=2026-11-30T12:00:00Z", "--json"}, 0, ""},
		{[]string{"doctor"}, 0, ""},
		{[]string{"doctor", "--since", "yesterday"}, 2, "doctor: --since yesterday is not RFC3339 UTC\n"},
	} {
		var out, errs bytes.Buffer
		code := Run(context.Background(), row.args, strings.NewReader(""), &out, &errs, "1.2.3")
		if code != row.code || errs.String() != row.stderr {
			t.Errorf("%v = %d, stderr %q; want %d, %q", row.args, code, errs.String(), row.code, row.stderr)
		}
		switch {
		case row.code != 0:
			if out.Len() != 0 {
				t.Errorf("%v printed %q; want nothing", row.args, out.String())
			}
		case row.args[len(row.args)-1] == "--json":
			var rows []struct{ Check string }
			if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) == 0 || rows[0].Check != "binary" {
				t.Errorf("%v = %q, %v; want the rows as JSON", row.args, out.String(), err)
			}
		default:
			for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
				if !grammar.MatchString(line) {
					t.Errorf("%v: line %q is outside the grammar", row.args, line)
				}
			}
		}
	}
}
