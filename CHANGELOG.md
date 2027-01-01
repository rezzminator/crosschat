# Changelog

Every release of crosschat. Versions follow [semantic versioning](https://semver.org); each release is the `main` commit tagged `v<version>`, with a GitHub release.

## [Unreleased]

### Added

- `crosschat help COMMAND`, `COMMAND --help` and `COMMAND -h` explain a command locally, even for a linked chat. Put `--` before a literal message of `-h` or `--help`.

- [omp](https://omp.sh) is the fourth engine: its chats are listed, started, resumed, forked, reloaded, named, retuned, interrupted, messaged, read and closed like the others. crosschat loads its extension into each omp chat it starts, with nothing to install; one opened another way takes messages after `crosschat join`, or with `omp.js` named under `extensions:` in omp's settings.
- crosschat adds nothing to an omp chat's context but its four tools and the messages sent to it: its extension brings no command, skill or prompt, and it passes omp no flag of its own that changes the context. A start with `--system-prompt`, `--system-prompt-template`, `--append-system-prompt`, `--skill`, `--tools`, `--no-tools` or `--trusted-extension` is refused, and no chat is recorded; every other omp flag you give, such as `-e`, `--hook`, `--config` or `--plugin-dir`, reaches omp as it is.
- `crosschat omp-extension` prints the path of the omp extension of the installed crosschat, for a loader that brings it into every omp.
- The plugin ships an omp loader that starts the installed crosschat adapter in chats you open yourself.
- A model asks another chat with `message` and `answer`, and goes on: the answer comes back to it as a message once that chat's turn ends, or the reason there is none.
- The settings file takes omp homes (agent folders), and `crosschat doctor` has omp's rows.

### Changed

- A model gets four tools in place of fifteen, the same in all four engines: `chats` (list the chats, or show one), `message`, `new_chat` and `end_chat`. Everything else stays on the command line, which `chats` names. A prompt, agent or permission rule that names an old tool needs the new name: `ls`, `status`, `last` and `whoami` are `chats`, `call` is `message`, `new` is `new_chat`, `kill` and `exit` are `end_chat`.
- A sub-agent gets none of these tools, in no engine: Claude Code, OpenCode and omp do not show them to it; Codex is given an empty list for it, and a call it makes all the same is refused.
- The database moves to schema 6, so it can hold omp chats. A crosschat process of an older version says the database is newer until it is updated or its chat restarts. While a chat still runs that older version, a scheduled message to a headless chat may be kept without starting its turn, until something else starts a turn for that chat.

### Fixed

- On Linux, a chat is no longer taken for ended, or its session for unknown, when it is looked at in the instant its process starts its next program.
- A chat that was just reloaded is no longer taken for ended when its old process reports its end after the new one started; it could then not be closed or messaged although it ran on.

### Removed

- `crosschat status` no longer has a model describe the chat: `--summary`, `--ask`, `--engine` and `--model` are gone, and are refused. `status` shows the last prompt and answer, `last` the whole answer, and `ask` puts a question to the chat itself.

## [0.1.0] — 2026-12-29

### Added

- One record of every Claude Code, Codex and OpenCode chat on the machine: engine, session id, folder, name, state, last prompt and last answer, read with `crosschat ls`, `status` and `last`; `ls` and `status` mark a chat nobody named, whose shown name is made from its folder, as `unnamed`, and their JSON says in `origin` whether crosschat started the chat. `ls --json` counts the chats a kill hid on this machine in `killed_count`.
- Messages between chats of different engines with no terminal multiplexer: `call` delivers the text to the receiving chat, which starts a turn on its own, and `wait` returns its answer. A message to a closed chat starts that turn when the chat next opens.
- The tools `ls`, `status`, `last`, `call`, `whoami` and `name`, as an MCP server for Claude Code and Codex and as native tools for OpenCode.
- Chats open, reload, show, move between spaces, take keys and close in tmux or in [Herdr](https://herdr.dev), a crosschat window being a tmux window or a Herdr tab. `--terminal auto` takes the terminal the caller runs in, else a running Herdr, else tmux, else none; a Herdr that is named, or runs and cannot be used, is an error, never another terminal.
- Chats open before crosschat was installed are listed with their last prompt and answer, and `join CHAT` or `join --all` brings crosschat into them: a Claude Code chat loads it in its running session, by itself when a message waits; a Codex or OpenCode chat restarts in its pane on the same session, only when asked.
- A message that is an engine's own command (`/compact`) runs through the engine's own interface once the chat is idle; one the engine runs only from its input is typed there, once the input is empty.
- A Codex chat takes messages before its first prompt and after an interrupted turn through Codex's app server; one crosschat starts runs on an app server of its own, which ends with the chat. An OpenCode chat crosschat opens has its session from the start, so it takes messages before its first prompt.
- `crosschat doctor` says for each installed engine whether it has the crosschat plugin.
- `ls --all` and `ls --killed` list the newest 100 and count the older ones in `left_out`; `--uncapped` lists them all; `--session S`, repeatable, keeps the chats whose current session id is one given.
- `ask --progress` shows what the chat does while it works, `ask --json` its tools and trace; `new --wait S` returns the first answer.
- `ask` and `new --wait` return the answer of the turn that took the message: a person's later prompt ends the wait with that answer, and a turn that ended with none (interrupted) is `turn_error`.
- `reload` takes `--then` more than once and `--hide`; a killed chat leaves `ls` (`ls --killed` lists it, `unkill` brings it back); `self` and a terminal name a chat; a session closed before crosschat was installed opens by its id. `open --here` resumes a chat in this terminal, `name` titles its window, `reload` refuses over a typed draft and waits for a chat that is still starting to show its input, `end`, `kill`, `ask`, `open` and `reload` right behind an `open` wait for the chat to start, `history --project` and `save --transcript` narrow or name the source, `new --wait` names the dialog that holds a new chat, and `call --wake` / `schedule set --wake` run a closed chat for one headless turn.
- A settings file, `~/.config/crosschat/settings.json`, names each engine's homes (accounts), the default one and the program that starts the engine: `new`, `reload` and `branch` take a home by its name, a chat started with none runs on its caller's home, and `new` as a tool takes `wait`.
- `crosschat doctor`, one health line per check; one of them names each engine process whose chat cannot be told, and why.
- `open` and `switch` take `--terminal auto|tmux|herdr`, a named terminal that cannot run being an error; `open --detached` starts or finds a chat and moves no terminal to it; `reload --new` gives the chat's name to the fresh chat and names the one left behind `NAME (before --new)`; `reload --bin PATH` sets the engine binary from then on, for an ended chat at its next `open`; `branch` takes `--bin`, `--env K=V` and engine arguments after `--`, over what the fork inherits.
- `new --here` makes this process the new chat's engine, in the terminal and folder it was typed in, so a shell function or launcher keeps its job, its signals and its exit code; `new --first ARG` (repeatable) gives the engine arguments of the first start alone, which no later start repeats, and an engine told there which session to resume keeps that session; `--env K` without a value takes it from crosschat's own environment, out of the process list. `new --terminal tmux --attach` works from inside another tmux.
- A thread Codex runs beside a chat in the chat's own process, to consolidate its memories or as a side conversation, is no chat and never takes the chat's place; a call from a side conversation comes from the chat it is beside.
- An engine started for a new chat that takes up a session another chat already has goes on as that chat: one record, not two.
- `keys --json` and `capture --json` carry `address` and `terminal`, `last --json` carries `engine` and `state`, and `keys --capture` returns the visible screen, without the scrollback.
- A launch line too long for one tmux message (a long prompt or environment) starts from a private one-shot script that removes itself.
- An engine process whose environment this user may not read is listed as unnamed rather than failing the look for open chats, and one that ends while it is read is taken as gone.
- No daemon, no listening port and no network use: every crosschat process is a child of an engine process and exits with it.
