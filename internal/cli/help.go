package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/rezzminator/crosschat/internal/engine"
	"github.com/rezzminator/crosschat/internal/tools"
)

func helpFlag(s string) bool { return s == "-h" || s == "--help" }

// Look only in flag positions. A message, prompt or engine argument can itself
// be --help. The link layer consumes --reply-via before the verb parser runs.
func (v verb) wantsHelp(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if helpFlag(a) {
			return true
		}
		if name, ok := strings.CutPrefix(a, "--"); ok && v.takesValue(name) {
			i++
		}
	}
	return false
}

func (v verb) help(e env, args []string, explicit bool) int {
	usage := strings.TrimSpace("usage: crosschat " + v.name + " " + v.args)
	if explicit && len(args) > 0 {
		if len(args) != 1 || !slices.Contains(strings.Fields(subcommands[v.name]), args[0]) {
			fmt.Fprintf(e.stderr, "crosschat help: unknown topic %q\n%s\n", strings.Join(args, " "), usage)
			return exitUsage
		}
	}
	fmt.Fprintln(e.stdout, usage)
	fmt.Fprintln(e.stdout, descriptions[v.name])
	return exitDone
}

var subcommands = map[string]string{
	"link":     "add ls test rename rm self",
	"schedule": "set ls rm",
	"work":     "turn finish reload join schedule answer",
}

// The grammar comes from the dispatcher. These are the choices it cannot
// express: which verb to use, defaults, side effects and how to recover.
var descriptions = map[string]string{
	"ls":     "List running chats and their addresses. --all includes recent ended chats; --uncapped lifts the limit. --killed includes hidden chats.",
	"status": "Inspect one chat by address from ls. An ended chat still prints its state and exits 3; no match exits 4. For the last answer use last.",
	"last":   "Print the last recorded answer, without sending a message. Use read for the surrounding conversation.",
	"call": fmt.Sprintf(`Send a message to an address from ls. Quote it as one argument or use --file instead (local targets only).
  crosschat call review 'Check the migration' --wait 120
  crosschat call --to review,docs --file request.txt
  crosschat call review -- --help
--to sends to each comma-separated address. --from names the sender. -- marks literal arguments.
--then queues a separate message after the preceding turn; repeat for more turns.
--force-now asks to interrupt the current turn. Without it a busy chat may still see the message mid-turn.
--wake asks to resume an ended chat. Otherwise mail can stay queued until resume.
--wait S waits up to S seconds (0 to %d) for the last answer. A queued or timed-out receipt can still exit 0.
Do not resend a queued message. Check status and last, or use ask for distinct answer exit codes.`, tools.MaxWait),
	"ask": fmt.Sprintf(`Send one quoted message to a running chat and wait for its answer. Use call for queued delivery.
  crosschat ask review 'What failed?' --timeout 120 --progress
--timeout S sets the wait in seconds (default %d); --settle S is the quiet period after the answer (default %d).
--progress reports activity on stderr. --now asks to interrupt the current turn. Use -- before a literal -h or --help.
Exit 5: delivered, still waiting; 6: not delivered; 7: another message intervened, so the answer may be to it; 8: turn failed.`, tools.AskTimeout, tools.AskSettle),
	"watch": "Watch chat addresses or quoted globs. --once stops watching each target after its first IDLE; --transitions reports changes. Times are seconds. --on-idle and --on-exit execute commands.",
	"schedule": `Send a message later. Use one address (positional or --chat); default to the calling chat.
  crosschat schedule set --in 10m --prompt 'Check the build' review
  crosschat schedule set --every weekly --at 09:00 --prompt 'Weekly review' review
--in and --every take weekly, Nd or a duration like 90m (minimum 1s). --at takes local HH:MM, 'YYYY-MM-DD HH:MM' or RFC 3339.
--every repeats; optionally set the first delivery with --in or --at, not both. --wake requests a resume.
Use schedule ls for IDs (--fired includes completed one-offs), then schedule rm ID to cancel.`,
	"whoami":               "Identify the calling chat. From a shell outside a chat, give --chat CHAT.",
	"name":                 "Rename the calling chat or the one named by --chat. Quote a name containing spaces.",
	"link":                 "Manage SSH links. Use link add NAME --host HOST, then link test NAME. Address a linked chat as NAME:CHAT. link self names this machine for replies.",
	"read":                 "Read the last transcript entry by chat address or .jsonl path. --tail N reads the last N entries (N >= 1). Use stream to follow new entries.",
	"stream":               "Follow transcript entries by address or .jsonl path. --from-start includes earlier entries; --no-follow stops at the current end. Quote the filter regex.",
	"find":                 "Find conversations matching text from a file. EXCERPT_FILE is a path, not a search phrase or chat name.",
	"history":              "Read recent messages by session ID prefix or .jsonl path (default 10). --project takes a single folder name. Use read for a chat address.",
	"save":                 "Write a conversation to FILE. Choose --chat or --transcript, or omit both for the calling chat.",
	"recover":              "Rebuild a Codex conversation from its thread ID or rollout path. This is not a general chat resume command.",
	"doctor":               "Check crosschat health. --since takes an RFC 3339 UTC timestamp.",
	"version":              "Print the crosschat version.",
	"new":                  "Start a chat. Quote a prompt as one argument or use --prompt-file, not both. --here replaces this process. --wait takes seconds; --progress requires --wait. Arguments after -- go to the engine.",
	"open":                 "Open a chat in a terminal. --here uses this terminal. To show a chat without replacing this one, use switch.",
	"switch":               "Show a chat in the terminal while keeping this chat running. To inspect its state without switching, use status.",
	"capture":              "Read the chat's terminal screen; --tail counts lines. Use read for the recorded transcript.",
	"keys":                 "Send keystrokes to a live terminal. --literal types text instead of key names. --delay is in milliseconds; --capture returns the screen.",
	"kill":                 "Request a stop after the current turn, or immediately with --now. An already ended chat is hidden. Use unkill to cancel a pending stop or unhide a chat.",
	"unkill":               "Cancel a pending kill or restore a hidden listing. This does not restart a stopped process.",
	"end":                  "Stop a running chat immediately. To let its turn finish, use kill without --now.",
	"exit":                 "Request that the calling chat stop after its turn finishes. Use kill to name another chat.",
	"reload":               "Reload the calling chat or --chat CHAT. --new starts a fresh session; --then supplies later prompts. Arguments after -- go to the engine.",
	"branch":               "Fork the calling chat or --chat CHAT. --name names the fork. Quote the optional prompt; arguments after -- go to the engine.",
	"join":                 "Bring an existing chat under crosschat control. This can restart the chat. --all targets all eligible chats.",
	"space":                "Move the calling chat or --chat CHAT to a Herdr space. Omit NAME to return it to its folder's space.",
	"resolve":              "Resolve an address from ls without sending a message. Exit 2 means ambiguous or invalid syntax; 4 means no match.",
	"tool":                 "Engine adapter. --list prints the model tools and their input schemas. A named tool reads its JSON arguments from stdin.",
	"hook":                 "Engine adapter. Read one hook event from stdin.",
	"mcp":                  "Start the MCP server on standard input and output.",
	"omp-extension":        "Print the path of the installed omp adapter.",
	"work":                 "Internal worker entry. Use the public chat commands instead of starting workers by hand.",
	engine.CodexScreenVerb: "Internal terminal entry. Use new or open to start a Codex chat.",
}
