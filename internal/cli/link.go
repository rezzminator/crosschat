package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/rezzminator/crosschat/internal/address"
	"github.com/rezzminator/crosschat/internal/link"
)

// linkVerbFlags are the flags of `link add`.
var linkVerbFlags = map[string]bool{"host": true, "bin": true}

// linkValued is every flag taking a value in any verb: such a value is never a chat target.
var linkValued = map[string]bool{
	"engine": true, "name": true, "directory": true, "model": true, "effort": true, "home": true, "terminal": true,
	"space": true, "prompt-file": true, "timeout": true, "settle": true, "env": true, "bin": true, "tail": true,
	"wait": true, "from": true, "then": true, "file": true, "to": true, "chat": true, "delay": true, "filter": true,
	"margin": true, "idle-after": true, "on-idle": true, "on-exit": true, "poll": true, "quiet-after": true,
	"reply-via": true, "host": true,
}

// linkTarget is, per verb that can cross a link, where its address sits: "" the first argument, else
// the flag carrying it.
var linkTarget = map[string]string{
	"status": "", "last": "", "read": "", "stream": "", "call": "", "ask": "", "capture": "", "keys": "",
	"kill": "", "unkill": "", "end": "", "open": "", "switch": "", "resolve": "",
	"watch": "", "schedule": "chat", "name": "chat", "reload": "chat", "branch": "chat", "space": "chat", "new": "name",
}

const replyViaFlag = "reply-via"

// routeLinks is the one call at the top of Run: a verb whose address is `{link}:{chat}` runs on that
// machine, `ls` gains the links' rows, `--reply-via` reaches the verb that records the sender. It returns
// the context and arguments the local verb then takes, or done with the exit code when it ran the verb.
func routeLinks(ctx context.Context, e env, args []string) (context.Context, []string, int, bool) {
	if len(args) == 0 || args[0] == "link" {
		return ctx, args, 0, false
	}
	verb := args[0]
	if verb == "ls" {
		return routeLs(ctx, e, args)
	}
	flag, crosses := linkTarget[verb]
	if !crosses {
		return ctx, args, 0, false
	}
	rest, reply := cutFlag(args, replyViaFlag)
	at, prefix, from, file, local := findTarget(rest, flag)
	_, to := cutFlag(rest, "to")
	if reply == "" && (local && !strings.Contains(to, ":") || !local && (at < 0 || !strings.Contains(rest[at], ":"))) {
		return ctx, rest, 0, false
	}
	cfg, err := link.Load()
	if err != nil {
		return ctx, args, fail(e, err), true
	}
	if reply != "" {
		ctx = link.WithReplyVia(ctx, cfg.ReplyAddress(reply))
	}
	if local {
		return routeCallTo(ctx, e, cfg, rest, to)
	}
	if at < 0 {
		return ctx, rest, 0, false
	}
	target, err := cfg.Parse(strings.TrimPrefix(rest[at], prefix))
	if err != nil {
		fmt.Fprintf(e.stderr, "crosschat %s: %v\n", verb, err)
		return ctx, args, 2, true
	}
	rest = append([]string{}, rest...)
	rest[at] = prefix + target.Chat
	if !target.IsRemote() {
		return ctx, rest, 0, false
	}
	if file && verb == "call" {
		fmt.Fprintln(e.stderr, "crosschat call: --file names a file on this machine and does not cross a link; pass the message text")
		return ctx, args, 2, true
	}
	if verb == "call" || verb == "ask" {
		rest, _ = cutFlag(rest, "from")
		if from == "" {
			if from, err = detectedSender(ctx); err != nil {
				return ctx, args, fail(e, err), true
			}
		}
		if from != "" {
			self, err := cfg.SelfName()
			if err != nil {
				return ctx, args, fail(e, err), true
			}
			rest = append(rest, "--reply-via", self+":"+from)
		}
	}
	tty := verb == "open" || verb == "switch"
	code, err := link.Run(ctx, target.Link, cfg.Links[target.Link], tty, rest, e.stdin, e.stdout, e.stderr)
	if err != nil {
		fmt.Fprintln(e.stderr, "crosschat:", err)
		return ctx, args, 1, true
	}
	return ctx, args, code, true
}

// routeCallTo sends `call --to` to each target on its own machine when one names a link: every
// target becomes one single-target call, its report line printed as it comes, exit 0 only when
// every call took it. With every target here the local verb sends them side by side.
func routeCallTo(ctx context.Context, e env, cfg link.Config, args []string, to string) (context.Context, []string, int, bool) {
	targets := strings.Split(to, ",")
	here := make([]string, len(targets))
	remote := false
	for i, t := range targets {
		target, err := cfg.Parse(t)
		if err != nil {
			fmt.Fprintf(e.stderr, "crosschat call: %v\n", err)
			return ctx, args, 2, true
		}
		here[i] = target.Chat
		remote = remote || target.IsRemote()
	}
	rest, _ := cutFlag(args, "to")
	if !remote {
		return ctx, append(rest, "--to", strings.Join(here, ",")), 0, false
	}
	code := 0
	for _, t := range targets {
		if c := run(ctx, e, append([]string{"call", t}, rest[1:]...)); code == 0 {
			code = c
		}
	}
	return ctx, args, code, true
}

// cutFlag removes `--name value` or `--name=value` from args and returns the rest and the value.
func cutFlag(args []string, name string) ([]string, string) {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--"+name && i+1 < len(args) {
			return append(append([]string{}, args[:i]...), args[i+2:]...), args[i+1]
		}
		if value, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
			return append(append([]string{}, args[:i]...), args[i+1:]...), value
		}
	}
	return args, ""
}

// findTarget locates the address of a verb's arguments (args[0] is the verb): its index, the flag prefix
// the value carries ("--name=" for an inline value), the value of --from, whether --file is given, and
// local when the verb's targets stay on this machine (call --to).
func findTarget(args []string, byFlag string) (at int, prefix, from string, file, local bool) {
	at = -1
	for i := 1; i < len(args); i++ {
		arg := args[i]
		isFlag := strings.HasPrefix(arg, "--") && arg != "--"
		name, _, inline := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		switch {
		case arg == "--":
			if byFlag == "" && at < 0 && i+1 < len(args) {
				at = i + 1
			}
			return
		case !isFlag:
			if byFlag == "" && at < 0 {
				at = i
			}
		case name == "to" && args[0] == "call":
			return -1, "", "", false, true
		case name == "file":
			file = true
		}
		if !isFlag || !linkValued[name] {
			continue
		}
		switch {
		case inline && name == byFlag:
			at, prefix = i, "--"+name+"="
		case inline && name == "from":
			from = arg[len("--from="):]
		case !inline && i+1 < len(args):
			i++
			if name == byFlag {
				at = i
			}
			if name == "from" {
				from = args[i]
			}
		}
	}
	return
}

// routeLs hands `ls` its links' rows. `--no-links` is the far side's own request: list here only.
func routeLs(ctx context.Context, e env, args []string) (context.Context, []string, int, bool) {
	rest, _ := cutSwitch(args, link.NoLinksFlag)
	if len(rest) != len(args) {
		return ctx, rest, 0, false
	}
	cfg, err := link.Load()
	if err != nil {
		return ctx, args, fail(e, err), true
	}
	if len(cfg.Links) == 0 {
		return ctx, args, 0, false
	}
	var flags []string
	asJSON := false
	for i := 1; i < len(args); i++ {
		switch name, value, _ := strings.Cut(args[i], "="); {
		case name == "--all":
			flags = append(flags, "--all")
		case name == "--json":
			asJSON = true
		case name == "--engine" && value != "":
			flags = append(flags, "--engine", value)
		case name == "--engine" && i+1 < len(args):
			i++
			flags = append(flags, "--engine", args[i])
		case name == "--directory" && value == "":
			i++
		}
	}
	listings := make(chan []link.Listing, 1)
	go func() { listings <- cfg.Gather(ctx, flags) }()
	var local bytes.Buffer
	code := Run(ctx, append(append([]string{}, args...), link.NoLinksFlag), e.stdin, &local, e.stderr, e.version)
	gathered := <-listings
	if code != 0 {
		e.stdout.Write(local.Bytes())
		return ctx, args, code, true
	}
	if asJSON {
		return ctx, args, writeJSONListing(e, local.Bytes(), gathered), true
	}
	e.stdout.Write(local.Bytes())
	writeTextListing(e.stdout, gathered)
	return ctx, args, 0, true
}

func cutSwitch(args []string, name string) ([]string, bool) {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg != name {
			out = append(out, arg)
		}
	}
	return out, len(out) != len(args)
}

func rowText(row map[string]any, key string) string {
	text, _ := row[key].(string)
	return text
}

// writeTextListing adds each link's rows under the local table, and one `{link}: unreachable (why)` line per failed link.
func writeTextListing(w io.Writer, gathered []link.Listing) {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, l := range gathered {
		if l.Err != nil {
			fmt.Fprintf(table, "%s: unreachable (%s)\n", l.Link, strings.TrimPrefix(l.Err.Error(), "link "+l.Link+" unreachable: "))
			continue
		}
		for _, row := range l.Chats {
			fmt.Fprintf(table, "%s:%s\t%s\t%s\t%s\n", l.Link, rowText(row, "address"), rowText(row, "engine"),
				rowText(row, "state"), filepath.Base(rowText(row, "directory")))
		}
	}
	table.Flush()
}

// writeJSONListing merges the links' rows into the local listing's chats, each row's address led by its
// link and a machine field; failed links go under "failures".
func writeJSONListing(e env, local []byte, gathered []link.Listing) int {
	var listing map[string]json.RawMessage
	var chats []json.RawMessage
	if err := json.Unmarshal(local, &listing); err != nil {
		return fail(e, fmt.Errorf("ls --json: local listing is not JSON: %w", err))
	}
	if err := json.Unmarshal(listing["chats"], &chats); err != nil {
		return fail(e, fmt.Errorf("ls --json: local listing has no chats array: %w", err))
	}
	type failure struct {
		Machine string `json:"machine"`
		Error   string `json:"error"`
	}
	failures := []failure{}
	for _, l := range gathered {
		if l.Err != nil {
			failures = append(failures, failure{l.Link, l.Err.Error()})
			continue
		}
		for _, row := range l.Chats {
			row["address"] = l.Link + ":" + rowText(row, "address")
			row["machine"] = l.Link
			raw, err := json.Marshal(row)
			if err != nil {
				return fail(e, err)
			}
			chats = append(chats, raw)
		}
	}
	listing["chats"], _ = json.Marshal(chats)
	listing["failures"], _ = json.Marshal(failures)
	out, err := json.MarshalIndent(listing, "", "  ")
	if err != nil {
		return fail(e, err)
	}
	fmt.Fprintln(e.stdout, string(out))
	return 0
}

// runLink is `crosschat link add|ls|test|rename|rm|self`.
func runLink(ctx context.Context, e env, c command) int {
	const usage = "usage: crosschat link add NAME --host HOST [--bin PATH] | ls | test [NAME] | rename OLD NEW | rm NAME | self [NAME]"
	if len(c.positional) == 0 {
		fmt.Fprintln(e.stderr, usage)
		return 2
	}
	cfg, err := link.Load()
	if err != nil {
		return fail(e, err)
	}
	sub, args := c.positional[0], c.positional[1:]
	refuse := func(err error) int { fmt.Fprintf(e.stderr, "crosschat link %s: %v\n", sub, err); return 2 }
	unknown := func(name string) int {
		fmt.Fprintf(e.stderr, "crosschat link %s: no link named %s\n", sub, name)
		return 4
	}
	save := func() int {
		if err := cfg.Save(); err != nil {
			return fail(e, err)
		}
		return 0
	}
	switch {
	case sub == "add" && len(args) == 1 && c.has("host"):
		if err := errors.Join(link.ValidateName(args[0]), link.ValidateHost(c.flags["host"])); err != nil {
			return refuse(err)
		}
		if _, ok := cfg.Links[args[0]]; ok {
			fmt.Fprintf(e.stderr, "crosschat link add: a link named %s exists (crosschat link rm %s first)\n", args[0], args[0])
			return 1
		}
		cfg = cfg.With(args[0], link.Link{Host: c.flags["host"], Bin: c.flags["bin"]})
		return save()
	case sub == "ls" && len(args) == 0:
		table := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
		for _, name := range cfg.Names() {
			row := name + "\t" + cfg.Links[name].Host
			if bin := cfg.Links[name].Bin; bin != "" {
				row += "\t" + bin
			}
			fmt.Fprintln(table, row)
		}
		table.Flush()
		return 0
	case sub == "test" && len(args) <= 1:
		names := cfg.Names()
		if len(args) == 1 {
			if _, ok := cfg.Links[args[0]]; !ok {
				return unknown(args[0])
			}
			names = args
		}
		code := 0
		for _, name := range names {
			var out, errOut bytes.Buffer
			bounded, cancel := context.WithTimeout(ctx, link.ListTimeout)
			exit, err := link.Run(bounded, name, cfg.Links[name], false, []string{"version"}, nil, &out, &errOut)
			cancel()
			switch {
			case err != nil:
				fmt.Fprintf(e.stdout, "%s\t%s\tunreachable (%s)\n", name, cfg.Links[name].Host, strings.TrimPrefix(err.Error(), "link "+name+" unreachable: "))
				code = 1
			case exit != 0:
				fmt.Fprintf(e.stdout, "%s\t%s\tfailed (exit %d: %s)\n", name, cfg.Links[name].Host, exit, strings.TrimSpace(errOut.String()))
				code = 1
			default:
				fmt.Fprintf(e.stdout, "%s\t%s\tok\t%s\n", name, cfg.Links[name].Host, strings.TrimSpace(out.String()))
			}
		}
		return code
	case sub == "rename" && len(args) == 2:
		old, ok := cfg.Links[args[0]]
		if !ok {
			return unknown(args[0])
		}
		if err := link.ValidateName(args[1]); err != nil {
			return refuse(err)
		}
		if _, ok := cfg.Links[args[1]]; ok {
			fmt.Fprintf(e.stderr, "crosschat link rename: a link named %s exists\n", args[1])
			return 1
		}
		cfg = cfg.Without(args[0]).With(args[1], old)
		return save()
	case sub == "rm" && len(args) == 1:
		if _, ok := cfg.Links[args[0]]; !ok {
			return unknown(args[0])
		}
		cfg = cfg.Without(args[0])
		return save()
	case sub == "self" && len(args) == 0:
		name, err := cfg.SelfName()
		if err != nil {
			return fail(e, err)
		}
		fmt.Fprintln(e.stdout, name)
		return 0
	case sub == "self" && len(args) == 1:
		if err := link.ValidateName(args[0]); err != nil {
			return refuse(err)
		}
		cfg.Self = args[0]
		return save()
	}
	fmt.Fprintln(e.stderr, usage)
	return 2
}

// detectedSender is the address of the chat this process runs inside, the
// sender of a message that crosses a link when no --from names one; "" for a shell.
func detectedSender(ctx context.Context) (string, error) {
	reg, err := open(ctx)
	if err != nil {
		return "", err
	}
	defer reg.Close()
	chat, err := detectCaller(ctx, reg)
	if err != nil || chat == nil {
		return "", err
	}
	return address.Of(ctx, reg, *chat)
}
