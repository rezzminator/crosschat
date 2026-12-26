<div align="center">

# crosschat

**One record of every Claude Code, Codex and OpenCode chat on your machine, and messages between them with no terminal multiplexer**

[![Version](https://img.shields.io/badge/version-0.1.0-blue)](./CHANGELOG.md)
[![License: MIT](https://img.shields.io/badge/license-MIT-green)](./LICENSE)
[![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux-lightgrey)](#install)
[![Built with Professor](https://img.shields.io/badge/built%20with-Professor-8A2BE2)](https://github.com/rezzminator/professor)

</div>

> **Status: not yet released.** Version 0.1.0 is in development. No release, tag or published binary exists, so the install commands below do not work yet.

crosschat keeps one local record of every chat you run in Claude Code, Codex and OpenCode: which engine, which folder, its name, whether it is busy or idle, the last prompt and the last answer. A chat in one engine can send a message to a chat in any other: the text arrives in the receiving chat, which starts a turn on its own and can answer back. No terminal multiplexer or window manager is needed, and no message is typed into a window; only three things are, into the chat's tmux or Herdr pane, each once its input is empty: an engine's own command (a message such as `/compact`), a message to a Codex chat whose last turn was interrupted, and one to a Codex chat that has had no prompt yet, which starts its first turn.

There is no daemon, no listening port and no network use. Every crosschat process is a child of an engine process and exits with it.

## Tools

The same 15 tools reach the model in every engine, and the `crosschat` command line runs them too.

| Tool | What it does |
|---|---|
| `ls` | Lists running chats: address, engine, name, state, folder, last activity. `all` adds ended chats, `killed` the killed ones: the newest 100 of each, saying how many older ones are left out, unless `uncapped`. |
| `status` | Shows one chat in full: ids, model, state, prompt count, last prompt, last answer time. |
| `last` | Returns the last answer of a chat. |
| `call` | Sends a message to another chat. With `wait`, returns its answer. |
| `whoami` | Shows the calling chat's own row and address. |
| `name` | Names a chat so others can address it. |
| `resolve` | Turns a chat address into its ids, state and terminal. |
| `new` | Starts a chat in a folder, in a new terminal window, in this very terminal (`--here`) or headless. |
| `open` | Shows a chat in a terminal window; an ended chat resumes there. |
| `kill` | Stops another chat once its current turn ends. |
| `unkill` | Cancels a pending kill, or lists a killed chat again. |
| `exit` | Stops the calling chat once its turn ends. |
| `capture` | Shows a chat's terminal screen as text. |
| `keys` | Types keys into a chat's terminal. |
| `save` | Appends a chat's conversation to a file. |

```sh
crosschat ls
crosschat call codex-review "Please check the migration in src/db" --wait 120
crosschat schedule set --every 168h --in 5m --prompt "Weekly review" codex-review
```

`schedule set` takes one of `--every`, `--in` or `--at`; beside `--every`, `--in` or `--at` says when the first fire is.

## Chats that were already open

A chat that was open before crosschat was installed is listed at once, with its last prompt and answer. To take messages it must load crosschat:

- **Claude Code** loads it without a restart: when a message waits for such a chat in tmux or Herdr, crosschat types `/reload-plugins` into it as soon as it is idle with an empty input. In any other terminal, type it yourself.
- **Codex and OpenCode** load it only at a start: `crosschat join CHAT` restarts the chat in its own pane, on the same session, once its turn ends. crosschat never does that unasked; the waiting message says so.

`crosschat join --all` does it for every such chat, and `crosschat doctor` names them.

## Install

Each engine installs it through its own plugin system. The commands below work once a release exists.

- **Claude Code:**

  ```sh
  claude plugin marketplace add rezzminator/crosschat
  claude plugin install crosschat@professor
  ```

- **Codex:**

  ```sh
  codex plugin marketplace add rezzminator/crosschat
  codex plugin add crosschat@professor
  ```

  Codex asks you to review and trust the plugin's hooks once.

- **OpenCode:** clone the repository, then install the plugin directory:

  ```sh
  git clone https://github.com/rezzminator/crosschat
  cd crosschat
  opencode plugin --global "file://$PWD/plugins/crosschat"
  ```

The plugin's launcher downloads the `crosschat` binary for your platform on first use and checks it against the checksums shipped with the plugin. The binary lives in `${CROSSCHAT_HOME:-~/.local/share/crosschat}/bin/{version}/`.

## Check it

```sh
plugins/crosschat/libexec/doctor
```

`doctor` runs `crosschat doctor`: one line per check, covering the record, each engine's hooks and tools, and the binary. A hook Codex has not yet trusted shows as never seen.

## Development

Build the binary with `make`, then point the launcher at it: `CROSSCHAT_BIN=/path/to/crosschat`. Load the plugin without installing it:

- Claude Code: `claude --plugin-dir plugins/crosschat`
- OpenCode: `OPENCODE_CONFIG_CONTENT='{"plugin":["file://'$PWD'/plugins/crosschat/opencode.js"]}' opencode`
- Codex: a scratch `CODEX_HOME` whose `config.toml` holds an `[mcp_servers.crosschat]` entry.

`scripts/release-check.sh` checks that the version agrees in every place; `scripts/build-release.sh` builds the four release binaries and their checksums; `scripts/leak-check.sh` scans for identifying content.

## 🎓 Built with Professor

crosschat is built and maintained with [Professor](https://github.com/rezzminator/professor), a fleet controller and discipline layer for Claude Code, Codex and OpenCode: chats that message each other, agents held to the project's rules, and gated releases. crosschat is the part of that messaging that works for any chat, whether or not Professor runs it.

## License

[MIT](./LICENSE)
