package link

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// ListTimeout bounds one link's answer to a listing, so a dead link never holds the others.
const ListTimeout = 5 * time.Second

// listTimeout is ListTimeout; tests shorten it.
var listTimeout = ListTimeout

// NoLinksFlag makes `ls` list this machine only: the remote side of a gathered listing runs with it,
// so a listing never fans out to a link's own links.
const NoLinksFlag = "--no-links"

// Listing is one link's answer to a gathered `ls`: its chat rows as the far side printed them, or why it gave none.
type Listing struct {
	Link  string
	Chats []map[string]any
	Err   error
}

// Gather runs `ls --json --no-links` (plus flags) on every link at once, ListTimeout each, in name order.
func (c Config) Gather(ctx context.Context, flags []string) []Listing {
	names := c.Names()
	out := make([]Listing, len(names))
	var group sync.WaitGroup
	for i, name := range names {
		group.Add(1)
		go func() {
			defer group.Done()
			bounded, cancel := context.WithTimeout(ctx, listTimeout)
			defer cancel()
			out[i] = Listing{Link: name}
			out[i].Chats, out[i].Err = list(bounded, name, c.Links[name], flags)
		}()
	}
	group.Wait()
	return out
}

func list(ctx context.Context, name string, l Link, flags []string) ([]map[string]any, error) {
	var stdout, stderr bytes.Buffer
	words := append([]string{"ls", "--json", NoLinksFlag}, flags...)
	code, err := Run(ctx, name, l, false, words, nil, &stdout, &stderr)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("%s ls exited %d: %s", name, code, lastLine(stderr.String(), "no message"))
	}
	var answer struct {
		Chats []map[string]any `json:"chats"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &answer); err != nil {
		return nil, fmt.Errorf("%s ls answered no listing: %w", name, err)
	}
	return answer.Chats, nil
}
