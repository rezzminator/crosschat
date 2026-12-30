# crosschat

**One record of every Claude Code, Codex, OpenCode and omp chat on your machine, and messages between them with no terminal multiplexer**

## What it does

Records each chat: engine, session, folder, name, state (`busy` or `idle`), last prompt and last answer. A chat can send a message to a chat in any engine; the receiver starts a turn on its own and can answer. No daemon and no listening port; the network is used only to download the binary once and, between linked machines, over your own ssh.

## Tools

`ls`, `status`, `last`, `call` (with `wait` to get the answer), `whoami` and `name`. Claude Code and Codex get them as an MCP server named `crosschat`; OpenCode gets them as `crosschat_ls`, `crosschat_status`, `crosschat_last`, `crosschat_call`, `crosschat_whoami` and `crosschat_name`; omp gets none, for it keeps its own context. The same verbs run on the command line: `crosschat ls`, `crosschat call TO MESSAGE --wait 120`.

Claude Code also gets the commands `/crosschat:reload`, `/crosschat:schedule`, `/crosschat:space` and `/crosschat:branch`. On Claude Code 2.1.287 or later a chat loads the plugin's function-hook module, and crosschat then renames, retunes (model, effort), interrupts and stops that running chat inside its own process (a retune leaves the home's default model and effort as they were); without it, a running chat keeps its title, a retune restarts the chat, an interrupt is an Escape keypress in its terminal, and a stop ends the process.

A chat that was open before crosschat was installed is listed at once. Claude Code loads crosschat without a restart, by `/reload-plugins`, typed for you in tmux or Herdr when a message waits and the input is empty; `crosschat join CHAT` restarts a Codex, OpenCode or omp chat in its pane, on the same session. A Codex chat that has had no prompt yet needs none of this: a message starts its first turn, given to Codex's app server, or typed into the pane once the input is empty when the chat runs under `--no-daemon`.

## Install

```sh
claude plugin install crosschat --marketplace rezzminator/professor
```

Or inside Claude Code: `/plugin install crosschat --marketplace rezzminator/professor`. Then start a new chat, or type `/reload-plugins`. It keeps itself up to date.

- Needs Claude Code 2.1.292 or later, macOS or Linux on amd64 or arm64, and `curl`.
- Update by hand: `claude plugin update crosschat@professor`. Remove: `claude plugin uninstall crosschat@professor`.
- Sends nothing.

crosschat is listed in Professor's marketplace from the first Professor release after 0.104.0; before it, the command answers that the plugin is not found.

- Codex: `codex plugin marketplace add rezzminator/professor`, then `codex plugin add crosschat@professor`. Review and trust the plugin's hooks once.
- OpenCode: `opencode plugin --global "file://$PWD/plugins/crosschat"` from a clone of the repository.
- omp: nothing for the chats crosschat starts. For those you open yourself, `crosschat join CHAT`, or the path of this folder's `omp.js` under `extensions:` in `~/.omp/agent/config.yml`: the file, never the folder, from which omp would take skills and commands too.

The launcher `libexec/crosschat` downloads a checksum-verified binary on first use into `${CROSSCHAT_HOME:-~/.local/share/crosschat}/bin/{version}/`. `CROSSCHAT_BIN` points it at a local build instead.

## Is it healthy?

`libexec/doctor` runs `crosschat doctor`: one line per check, read-only. A Codex hook not yet trusted shows as never seen.

Source, design and issues: [github.com/rezzminator/crosschat](https://github.com/rezzminator/crosschat).

Built and maintained with [Professor](https://github.com/rezzminator/professor).
