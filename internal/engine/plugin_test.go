package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rezzminator/crosschat/internal/testjail"
)

// tree names everything under root.
func tree(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		names = append(names, strings.TrimPrefix(path, root))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestClaudePluginAsksOnlyAHomeThatHoldsState(t *testing.T) {
	bin := t.TempDir()
	// As Claude does: its state is $CLAUDE_CONFIG_DIR/.claude.json, else
	// $HOME/.claude.json, written with a backups folder when missing.
	fake := `#!/bin/sh
dir=${CLAUDE_CONFIG_DIR-$HOME}
printf '%s' "${CLAUDE_CONFIG_DIR-absent}" > "` + bin + `/asked"
mkdir -p "$dir/backups" && { [ -e "$dir/.claude.json" ] || echo '{}' > "$dir/.claude.json"; }
echo '[{"id":"crosschat@shelf","version":"1","enabled":true}]'
`
	if err := testjail.WriteExecutable(filepath.Join(bin, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	const (
		none = iota // Claude is not run
		withHome
		without
		fails
	)
	for _, row := range []struct {
		name  string
		home  string   // under the case's root; HOME is the root, the default home .claude
		state []string // state files there
		loops []string // paths there no stat can read
		files []string // plain files there
		want  int
	}{
		{name: "a home without state", home: "other", files: []string{"other/settings.json"}, want: none},
		{name: "a home not made", home: "other", want: none},
		{name: "a home with state", home: "other", state: []string{"other/.claude.json"}, want: withHome},
		{name: "another home beside the default one's state", home: "other", state: []string{".claude.json"}, want: none},
		{name: "the default home without state", home: ".claude", want: none},
		{name: "the default home with its own state", home: ".claude", state: []string{".claude/.claude.json"}, want: withHome},
		{name: "the default home with both", home: ".claude", state: []string{".claude/.claude.json", ".claude.json"}, want: withHome},
		{name: "the default home with the state beside it", home: ".claude", state: []string{".claude.json"}, want: without},
		{name: "the default home spelled with a slash", home: ".claude/", state: []string{".claude.json"}, want: without},
		{name: "a home that is a file", home: "other", files: []string{"other"}, want: fails},
		{name: "unreadable state", home: "other", loops: []string{"other/.claude.json"}, want: fails},
		{name: "unreadable state beside the default home", home: ".claude", loops: []string{".claude.json"}, want: fails},
	} {
		t.Run(row.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			home := root + "/" + row.home
			// Set in this process, so a case asked without it proves it was taken out.
			t.Setenv("CLAUDE_CONFIG_DIR", "/this/process")
			os.Remove(filepath.Join(bin, "asked"))
			for _, path := range slices.Concat(row.state, row.files, row.loops) {
				path = filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range slices.Concat(row.state, row.files) {
				if err := os.WriteFile(filepath.Join(root, path), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range row.loops {
				if err := os.Symlink(filepath.Join(root, path), filepath.Join(root, path)); err != nil {
					t.Fatal(err)
				}
			}
			before := tree(t, root)
			found, err := Claude{}.Plugin(context.Background(), home)
			asked, readErr := os.ReadFile(filepath.Join(bin, "asked"))
			if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
				t.Fatal(readErr)
			}
			switch row.want {
			case none:
				if found != "" || !errors.Is(err, ErrUnopened) || !errors.Is(err, ErrNoHome) || string(asked) != "" {
					t.Errorf("Plugin = %q, %v, asked with %q; want ErrUnopened, not asked", found, err, asked)
				}
				if after := tree(t, root); !slices.Equal(after, before) {
					t.Errorf("files are %q; want %q", after, before)
				}
			case fails:
				if found != "" || err == nil || errors.Is(err, ErrNoHome) || string(asked) != "" {
					t.Errorf("Plugin = %q, %v, asked with %q; want the stat's error, not asked", found, err, asked)
				}
			default:
				want := home
				if row.want == without {
					want = "absent"
				}
				if found != "crosschat@shelf 1" || err != nil || string(asked) != want {
					t.Errorf("Plugin = %q, %v, asked with %q; want crosschat@shelf 1, asked with %q", found, err, asked, want)
				}
			}
		})
	}
}
