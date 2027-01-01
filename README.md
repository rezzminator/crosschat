<div align="center">

# crosschat

**One record of every Claude Code, Codex, OpenCode and omp chat on your machine, and messages between them with no terminal multiplexer**

[![Version](https://img.shields.io/badge/version-0.1.0-blue)](./CHANGELOG.md)
[![License: MIT](https://img.shields.io/badge/license-MIT-green)](./LICENSE)
[![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux-lightgrey)](#install)
[![Built with Professor](https://img.shields.io/badge/built%20with-Professor-8A2BE2)](https://github.com/rezzminator/professor)

</div>

crosschat keeps one local record of every chat you run in Claude Code, Codex, OpenCode and [omp](https://omp.sh): which engine, which folder, its name, whether it is busy or idle, the last prompt and the last answer. A chat in one engine can send a message to a chat in any other: the text arrives in the receiving chat, which starts a turn on its own and can answer back. No terminal multiplexer or window manager is needed, and no message is typed into a window, with two exceptions, each typed into the chat's tmux or Herdr pane once its input is empty: a command the engine runs only from its own input (`/status` in Codex; `/compact` runs without typing in all four), and, in a Codex chat running under `--no-daemon`, a message that comes before the first prompt or after an interrupted turn, which no other process can hand to such a chat. A Codex chat crosschat starts avoids that second case: it runs on an app server of its own, in its own terminal, which ends with it. An argument that server does not take (`--add-dir`, `--profile`, a resume with `--dangerously-bypass-hook-trust`) starts the chat under plain `--no-daemon`.

There is no daemon and no listening port; the network is used only to download the binary once and, between linked machines, over your own ssh. Every crosschat process is a child of an engine process and exits with it.

## Tools

A main chat gets the same four tools in Claude Code, Codex, OpenCode and omp. A sub-agent gets none of them, in any engine.

| Tool | What it does |
|---|---|
| `chats` | Lists the running chats: address, engine, state, folder, last activity; `ended` adds the newest 100 ended ones. With `chat`, shows one: its last request, its last answer, and the file with its conversation. |
| `message` | A busy chat may see the message mid-turn. With `answer`, a running chat's reply comes back automatically. An ended chat gets the message on resume; ask it to reply. |
| `new_chat` | Starts a chat in a window of its own, by default with the engine and in the folder of the chat that asks. |
| `end_chat` | Ends a chat once its running turn is over: another one, or the chat itself. |

`crosschat --help` lists every verb. `crosschat help call` and `crosschat call --help` explain the same command without contacting a chat. Use `--` before a literal message like `--help`: `crosschat call review -- --help`. The most used:

| Command | What it does |
|---|---|
| `ls`, `status`, `last`, `whoami`, `read` | Read what the record holds: all chats, one in full, its last answer, the calling chat's own row, a conversation. |
| `call`, `ask` | Send a message; `call --wait` and `ask` print the answer. |
| `new`, `open`, `kill`, `unkill`, `exit`, `end` | Start, show, stop. `kill` waits for the turn to end; `unkill` takes that back. |
| `name`, `branch`, `reload`, `space` | Rename, fork, restart or move a chat. |
| `capture`, `keys` | Show a chat's terminal screen, type keys into it. |
| `schedule`, `watch` | Send a message later or again and again; report when a chat is idle. |
| `save`, `find`, `history` | Keep or search conversations. |

```sh
crosschat ls
crosschat call codex-review "Please check the migration in src/db" --wait 120
crosschat schedule set --every 168h --in 5m --prompt "Weekly review" codex-review
```

`schedule set` takes one of `--every`, `--in` or `--at`; beside `--every`, `--in` or `--at` says when the first fire is.

## Chats that were already open

A chat that was open before crosschat was installed is listed at once, with its last prompt and answer. To take messages it must load crosschat:

- **Claude Code** loads it without a restart: when a message waits for such a chat in tmux or Herdr, crosschat types `/reload-plugins` into it as soon as it is idle with an empty input. In any other terminal, type it yourself.
- **Codex, OpenCode and omp** load it only at a start: `crosschat join CHAT` restarts the chat in its own pane, on the same session, once its turn ends. crosschat never does that unasked; the waiting message says so.

`crosschat join --all` does it for every such chat, and `crosschat doctor` names them.

## Settings: accounts and launch command

`${XDG_CONFIG_HOME:-~/.config}/crosschat/settings.json` is optional. You, or a program that manages your engines, write it; crosschat only reads it, at every start of a chat.

```json
{
  "engines": {
    "claude": {
      "homes": { "personal": "~/.claude", "work": "~/.claude-work" },
      "default": "work",
      "bin": "~/bin/start-claude"
    },
    "codex": { "homes": { "work": "~/.codex-work" }, "default": "work" }
  }
}
```

- `homes`: configuration folders of Claude Code or Codex, or agent folders of omp (`~/.omp/agent`), by name (letters, digits, `_ . @ -`). `new`, `reload` and `branch` take such a name, or a path, as `home`; the model sees the names in the `new` tool.
- `default`: the home of a new chat whose caller names none. A caller of the same engine passes on its own home first.
- `bin`: the program that starts the engine for every new chat, a command on `PATH` or an absolute path. It gets the engine's own arguments and the home in `CLAUDE_CONFIG_DIR`, `CODEX_HOME` or `PI_CODING_AGENT_DIR`, and must become the engine (`exec`). `CROSSCHAT_ENV` names, separated by commas, the variables this chat was given, so a program that cleans the environment knows which to keep.

Every key may be left out. A path is absolute or starts with `~/`. A file that is malformed, or holds an unknown key, is not used at all: chats start as without it, a home given by name is refused, and `crosschat doctor` says why in its `settings` row.

## Install

```sh
claude plugin install crosschat --marketplace rezzminator/professor
```

Or inside Claude Code: `/plugin install crosschat --marketplace rezzminator/professor`. Then start a new chat, or type `/reload-plugins`. It keeps itself up to date.

- Needs Claude Code 2.1.292 or later, macOS or Linux on amd64 or arm64, and `curl`.
- Update by hand: `claude plugin update crosschat@professor`. Remove: `claude plugin uninstall crosschat@professor`.
- Sends nothing.

crosschat is listed in Professor's marketplace from the first Professor release after 0.104.0; before it, the command answers that the plugin is not found.

### Codex, OpenCode and omp

Codex:

```sh
codex plugin marketplace add rezzminator/professor
codex plugin add crosschat@professor
```

`marketplace 'professor' is already added from a different source`: run `codex plugin marketplace remove professor`, then the two commands again; your installed plugins stay.

Codex asks you to review and trust the plugin's hooks once.

OpenCode: clone the repository, then install the plugin directory:

```sh
git clone https://github.com/rezzminator/crosschat
cd crosschat
opencode plugin --global "file://$PWD/plugins/crosschat"
```

omp: nothing to install for the chats crosschat starts; it loads its extension into each (`omp -e`). For a chat you open yourself, run `crosschat join CHAT` once, or clone the repository and name the extension's file in `~/.omp/agent/config.yml`:

```yaml
extensions:
  - /path/to/crosschat/plugins/crosschat/omp.js
```

To use the adapter from an installed crosschat binary, name `plugins/crosschat/omp/index.ts` in `extensions:` instead. The loader uses `CROSSCHAT_BIN` if set, otherwise `${CROSSCHAT_HOME:-~/.local/share/crosschat}/bin/crosschat`. It does nothing if the binary is absent, and the adapter runs only once even when loaded twice. A program that manages your omp can use this loader or call `crosschat omp-extension` directly to get the installed adapter's path.

Name the file, never its folder: from a folder omp would also take the skills and commands beside it. The extension reports the chat and hands it the messages sent to it. In a main chat it registers the four tools. It adds nothing else to what the model reads: no command, skill or prompt. crosschat passes omp no flag of its own that changes the context, and refuses to start an omp chat with `--system-prompt`, `--system-prompt-template`, `--append-system-prompt`, `--skill` or `--tools`, and with `--no-tools` or `--trusted-extension`, under which omp loads no extension. Every other omp flag you give, such as `-e`, `--hook`, `--config` or `--plugin-dir`, is your choice and reaches omp as it is, whatever it adds.

The plugin's launcher downloads the `crosschat` binary for your platform on first use and checks it against the checksums shipped with the plugin. The binary lives in `${CROSSCHAT_HOME:-~/.local/share/crosschat}/bin/{version}/`.

## Check it

```sh
plugins/crosschat/libexec/doctor
```

`doctor` runs `crosschat doctor`: one line per check, covering the record, each engine's hooks and tools, and the binary. A hook Codex has not yet trusted shows as never seen.

## For agents

- Install: `claude plugin install crosschat --marketplace rezzminator/professor`. It ends with `✔ Successfully installed plugin: crosschat@professor (scope: user)`. Every option is optional.
- Version: `claude --version` must print 2.1.292 or later; `claude update` fixes an older one.
- Runs: the `crosschat` binary on hook events and as an MCP server, each a child of the chat. The first run downloads it from the GitHub release and checks it against the plugin's checksums. Renaming, retuning and interrupting a running chat in place needs Claude Code 2.1.287 or later.
- Writes: `~/.local/share/crosschat/` (the binary) and `~/.local/state/crosschat/` (the record of your chats with each last prompt and answer, logs). Once, in `~/.claude/settings.json`, it turns on Claude Code's auto-update for the marketplace it came from (with `FORCE_AUTOUPDATE_PLUGINS=1` when Claude Code's own updater is off; switch it off in `/plugin` → Marketplaces).
- Sends: nothing; the messages between chats stay on the machine, or go over your own ssh to a machine you linked.
- Check: `claude plugin list` shows `crosschat@professor` with `Status: ✔ enabled`; `~/.local/share/crosschat/bin/crosschat ls` lists the chat.
- Remove: `claude plugin uninstall crosschat@professor`. Those two folders, your chat record included, stay until you delete them.
- `Cannot add marketplace "professor"` or `Marketplace "professor" is already added from a different source`: another repository was added under that name. `claude plugin marketplace remove professor` removes it, its plugins and their saved options; then run the install command again for each plugin.

## Development

Build the binary with `make`, then point the launcher at it: `CROSSCHAT_BIN=/path/to/crosschat`. Load the plugin without installing it:

- Claude Code: `claude --plugin-dir plugins/crosschat`
- OpenCode: `OPENCODE_CONFIG_CONTENT='{"plugin":["file://'$PWD'/plugins/crosschat/opencode.js"]}' opencode`
- omp: `omp -e plugins/crosschat/omp.js`
- Codex: a scratch `CODEX_HOME` whose `config.toml` holds an `[mcp_servers.crosschat]` entry.

`scripts/release-check.sh` checks that the version agrees in every place; `scripts/build-release.sh` builds the four release binaries and their checksums; `scripts/leak-check.sh` scans for identifying content.

## 🎓 Built with Professor

crosschat is built and maintained with [Professor](https://github.com/rezzminator/professor), a fleet controller and discipline layer for Claude Code, Codex and OpenCode: chats that message each other, agents held to the project's rules, and gated releases. crosschat is the part of that messaging that works for any chat, whether or not Professor runs it.

## License

[MIT](./LICENSE)
