package launch

import (
	"reflect"
	"testing"
)

func TestSpecRoundTrip(t *testing.T) {
	for _, row := range []struct {
		name string
		raw  string
		want Spec
		err  string
	}{
		{"empty", "", Spec{}, ""},
		{"whole", `{"bin":"/opt/c","args":["--x"],"env":{"K":"V"},"dir":"/w"}`, Spec{Bin: "/opt/c", Args: []string{"--x"}, Env: map[string]string{"K": "V"}, Dir: "/w"}, ""},
		{"malformed", `{"bin":`, Spec{}, "launch spec: unexpected end of JSON input"},
	} {
		t.Run(row.name, func(t *testing.T) {
			got, err := Decode(row.raw)
			if e := errString(err); e != row.err || !reflect.DeepEqual(got, row.want) {
				t.Fatalf("Decode(%q) = %+v, %q; want %+v, %q", row.raw, got, e, row.want, row.err)
			}
			if err == nil && row.raw != "" && got.Encode() != row.raw {
				t.Fatalf("Encode = %s; want %s", got.Encode(), row.raw)
			}
		})
	}
	if got := (Spec{}).BinOr("claude"); got != "claude" {
		t.Fatalf("BinOr = %q; want claude", got)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
