# crosschat

**One record of every Claude Code, Codex and OpenCode chat on your machine, and messages between them with no terminal multiplexer**

Not yet released: version 0.1.0 is in development.

## What it does

Records each chat: engine, session, folder, name, state (`busy` or `idle`), last prompt and last answer. A chat can send a message to a chat in any engine; the receiver starts a turn on its own and can answer. No daemon, no listening port, no network use.

## Tools

`ls`, `status`, `last`, `call` (with `wait` to get the answer), `whoami` and `name`. Claude Code and Codex get them as an MCP server named `crosschat`; OpenCode gets them as `crosschat_ls`, `crosschat_status`, `crosschat_last`, `crosschat_call`, `crosschat_whoami` and `crosschat_name`. The same verbs run on the command line: `crosschat ls`, `crosschat call TO MESSAGE --wait 120`.

Claude Code also gets the commands `/crosschat:reload`, `/crosschat:schedule`, `/crosschat:space` and `/crosschat:branch`. Started with `CLAUDE_CODE_ENABLE_FUNCTION_HOOKS=1`, a Claude Code chat loads the plugin's function-hook module, and crosschat then renames, retunes (model, effort), interrupts and stops that running chat inside its own process (a retune leaves the home's default model and effort as they were); without it, a running chat keeps its title, a retune restarts the chat, an interrupt is an Escape keypress in its terminal, and a stop ends the process.

A chat that was open before crosschat was installed is listed at once. Claude Code loads crosschat without a restart, by `/reload-plugins`, typed for you in tmux or Herdr when a message waits and the input is empty; `crosschat join CHAT` restarts a Codex or OpenCode chat in its pane, on the same session. A Codex chat that has had no prompt yet needs none of this: a message is typed into its pane once the input is empty, as its first prompt.

## Install

- Claude Code: `claude plugin marketplace add rezzminator/crosschat`, then `claude plugin install crosschat@professor`.
- Codex: `codex plugin marketplace add rezzminator/crosschat`, then `codex plugin add crosschat@professor`. Review and trust the plugin's hooks once.
- OpenCode: `opencode plugin --global "file://$PWD/plugins/crosschat"` from a clone of the repository.

The launcher `libexec/crosschat` downloads a checksum-verified binary on first use into `${CROSSCHAT_HOME:-~/.local/share/crosschat}/bin/{version}/`. `CROSSCHAT_BIN` points it at a local build instead.

## Is it healthy?

`libexec/doctor` runs `crosschat doctor`: one line per check, read-only. A Codex hook not yet trusted shows as never seen.

Source, design and issues: [github.com/rezzminator/crosschat](https://github.com/rezzminator/crosschat).

Built and maintained with [Professor](https://github.com/rezzminator/professor).
