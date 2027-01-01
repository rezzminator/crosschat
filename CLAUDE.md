# crosschat — one record of every Claude Code, Codex, OpenCode and omp chat, and messages between them

A message starts a turn in a live chat on this machine: a double delivery spends a turn nobody asked for, a lost one drops a request. The registry is the only record of every chat ever seen.

Where Vocabulary or Runtime disagrees with the code on a path, command or convention, follow the code and name each mismatch in your reply; `# Rules` binds regardless.

# Vocabulary

- binary: command dispatch · `cmd/crosschat/`
- chat: one main session of Claude Code, Codex, OpenCode or omp, its chat id kept across `/clear`, compaction and resume, with a chain of every engine session id it had; a sub-agent is never a chat · `internal/registry/`
- registry: the SQLite database of every chat, its session chain and its mailbox; an older schema migrates forward on open, a newer one is an error naming both numbers · `internal/registry/`
- state: `${CROSSCHAT_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/crosschat}`, holding `crosschat.db` · `internal/paths/`
- recording door: `registry.Record`, the one writer of what an engine says of a chat; capture, adopt and the waker's refresh each map their input to one event and record it there; the columns crosschat itself owns (hosting, terminal, launch, space, a kill) go through `registry.Mint` and `registry.Set` · `internal/registry/`
- reap: closes a running chat whose host is gone as `lost`, or whose terminal went before any process reported, and frees a stale claim; every reader runs it first, wakers only its process half · `internal/registry/`
- host: the engine process a chat runs in, known by pid and start time; a Codex chat crosschat starts in a terminal is hosted by a private app server in its own pane, which ends with the chat (one started with an argument that server refuses, such as `--add-dir`, runs under plain `--no-daemon`); Codex's shared app server, which runs the hooks and MCP children of many chats, is no chat's host · `internal/proc/`, `internal/engine/codexscreen.go`
- address: text resolving to exactly one chat — `self`, exact terminal ref of a running chat, `name#{hex}`, engine session id, chat-id prefix or name; ambiguous, unknown and unreadable registry are three distinct errors · `internal/address/`
- link: another machine's crosschat, reached over `ssh` by the address `{link}:{chat}`; links are kept in `${XDG_CONFIG_HOME:-$HOME/.config}/crosschat/links.json` · `internal/link/`
- engine: the `Engine` interface, one file per engine (`claude`, `codex`, `opencode`, `omp`; Codex's app server in `codexserver.go` and `codexscreen*.go`), looked up only through `engine.For`; what only some engines can do is an optional interface beside it · `internal/engine/`, `internal/engine/capability.go`
- capture: hook stdin, and the lines of the OpenCode plugin and the omp extension to `watch`, mapped to recording-door events · `internal/capture/`
- autoupdate: turns on Claude Code's marketplace auto-update, once per config directory, at a Claude chat's start · `internal/autoupdate/`
- adopt: the scan that records chats no hook reported, from this user's engine processes and the engines' own stores, by reading only · `internal/adopt/`, `internal/engine/adopt.go`
- join: crosschat loaded into a chat open before it was installed; Claude Code in place, Codex, OpenCode and omp by a restart only a person orders · `internal/tools/join.go`
- claim: the atomic mark that hands one delivery path a message, so no two paths deliver it · `internal/registry/`
- wake: the receiver's own adapter injecting its claimed mail — Claude Code's per-session socket written by its MCP child; for Codex, `turn/start` on the app server that runs the thread, else `codex queue`, both from its MCP child; OpenCode's `client.session.promptAsync` in its plugin; omp's `pi.sendUserMessage` in its extension; typed into the chat's terminal, once the input is free, only as the fallback in two cases: an engine's own command (`/…`) with no native route, and mail no app server takes for a Codex chat that has had no prompt yet or whose last turn was interrupted, neither of which `codex queue` serves · `internal/engine/`, `internal/waker/`, `internal/tools/join.go`
- waker: the per-host claim-and-wake loop, inside `crosschat mcp` for Claude Code and Codex, inside `crosschat watch --engine {opencode|omp}` for OpenCode and omp; on Codex's shared app server it serves every chat of its home that has no waker of its own · `internal/waker/`
- headless chat: a chat with no terminal; each batch of its mail is one engine turn run by a worker · `internal/tools/work.go`
- worker: a detached `crosschat work {kind}` process: a headless chat's turn, a kill's finish, a reload, a join, the schedule runner · `internal/worker/`
- terminal: the tmux and Herdr backends that open, respawn, show, place, type into and close a chat's pane, each act on a stored ref first proving the chat's process runs there; its ref is `tmux:{socket}:{pane id}` or `herdr:{socket}:{terminal id}` · `internal/terminal/`
- hook drain: the claim at a prompt and at a turn's end whose answer the engine is sure to read, handed over in the hook's output; catches what the wake missed · `internal/capture/`
- envelope: a delivered message's text, the body plus one line naming the sender and how to reply, by the message tool, or that it is an answer brought back; an engine's own command goes bare · `internal/envelope/`
- tools: one implementation behind the MCP server, the CLI and OpenCode's native tools; `Specs` lists those every surface serves; omp's model gets none · `internal/tools/`
- MCP server: `crosschat mcp --engine {claude|codex}` over stdio, OpenCode and omp using none; without `--engine` it serves a program, with no waker and no calling chat · `internal/mcpserver/`
- CLI: verbs, rendering and the internal entries `hook`, `mcp`, `watch --engine`, `tool`, `work`, `codex-screen` · `internal/cli/`
- doctor: one `{ok|WARN|FAIL} {check}: {text}[ — fix: {fix}]` row per check, exit 0 once it ran whatever it found, 2 when it could not run; takes `--since` · `internal/doctor/`, `plugins/crosschat/libexec/doctor`
- testjail: isolated home, state and environment per test package · `internal/testjail/`
- plugin: the installable directory — Claude Code and Codex manifests and hooks, the Codex MCP entry, the OpenCode plugin, the omp extension, chat commands, launcher, doctor script, release checksums · `plugins/crosschat/`
- Codex skills: the chat commands as Codex takes them · `plugins/crosschat/skills/`, generated from `plugins/crosschat/commands/` by `make skills`
- Claude Code module: the function-hook module that interrupts, renames, retunes or stops its own session, or runs a slash command in it, when crosschat asks · `plugins/crosschat/hooks/claude-module.mjs`, tested in `tests/`
- omp extension: one `watch` child per omp process, reporting the main session's events and handing it its messages, and the four tools in a main chat; crosschat gives its own copy of it to each omp it starts, written to `{state}/omp/` · `plugins/crosschat/omp.js`, `extension.go`, `internal/engine/omp.go`
- omp loader: starts the installed binary's adapter in an omp chat opened outside crosschat; `crosschat omp-extension` gives it the adapter's path · `plugins/crosschat/omp/index.ts`, `plugins/crosschat/omp-loader.test.mjs`
- launcher: installs a checksum-verified versioned binary into `${CROSSCHAT_HOME:-$HOME/.local/share/crosschat}/bin/{version}/`, behind a stable `crosschat` link beside the version directories; with `CROSSCHAT_BIN` set it execs that local build instead · `plugins/crosschat/libexec/crosschat`
- marketplace: the Claude Code and Codex plugin listings · `.claude-plugin/marketplace.json`, `.agents/plugins/marketplace.json`
- leak gate: the identifying-content scan over tracked files; its private terms come from `$LEAK_TERMS`, else the gitignored `leak-terms.txt` beside it, and no terms is a failure · `scripts/leak-check.sh`
- release: version and checksum gates, reproducible assets · `scripts/release-check.sh`, `scripts/build-release.sh`
- live proof: real engine sessions in private tmux servers: a message crossing every engine pair and back, the lifecycle, messaging, module and join of real chats, and ten messages each to a fresh, idle, busy and interrupted chat of every engine with no key typed by crosschat; only `lifecycle-herdr` runs Herdr, on a private server · `scripts/live-proof.sh`
- CI: the pull-request checks, the on-demand check and the publish on merge · `.github/workflows/`

# Runtime

## Local

- Checks run on the host from the module root, testjail isolating every test package. One package: `go test ./internal/{package}`; one test: add `-run {Test}`; full check: `make check`, the leak gate last; release check: `git fetch origin main`, then `make release-check`.
- Live tier, outside `make check`: `scripts/live-proof.sh {claude|codex|opencode|omp|matrix|lifecycle|lifecycle-codex|lifecycle-herdr|lifecycle-opencode|lifecycle-omp|messaging|module|join|delivery|delivery-claude|delivery-codex|delivery-opencode|delivery-omp|full}`; omp runs only with `OMP_MODEL` and `OMP_KEY_VAR` set; `full` skips `lifecycle-herdr` and `delivery`; it leaves no session behind.
- Herdr tier, outside `make check`, Linux only: `go test -count=1 -tags herdrlive -run Live ./internal/terminal`; it starts and stops its own private Herdr server.
- Local build: `go build -o crosschat ./cmd/crosschat` (gitignored); the launcher runs it under `CROSSCHAT_BIN={repo}/crosschat`.
- Claude Code loads the plugin unpublished with `claude --plugin-dir {repo}/plugins/crosschat`.
- OpenCode loads it with `OPENCODE_CONFIG_CONTENT='{"plugin":["file://{repo}/plugins/crosschat/opencode.js"]}'`.
- omp loads it with `omp -e {repo}/plugins/crosschat/omp.js`.
- Codex loads it from a scratch `CODEX_HOME` whose `config.toml` holds `[mcp_servers.crosschat]` with `default_tools_approval_mode = "approve"` and whose `hooks.json` holds the hooks of `plugins/crosschat/hooks/codex-hooks.json`, started with `--dangerously-bypass-hook-trust`; the operator's `auth.json` is copied in at mode 0600 and removed with the scratch home.
- Build the release assets and refresh the launcher's sums: `scripts/build-release.sh --write-sums`; reproduce the committed sums: `scripts/release-check.sh --release`.
- Scratch: `/tmp/crosschat/{purpose}/`.

## CI

- `.github/workflows/ci.yml` on every pull request to `main`, never on a push: `check` (`make check`) on Linux and macOS, `release` (`make release`: the version moved past main's, every version place agrees, the committed sums match a fresh build) and `ci`, green only when every one succeeded.
- `.github/workflows/check.yml` runs the same `check` on any branch by hand: `gh workflow run check.yml --ref {branch}`.
- Merging into `main` runs `.github/workflows/publish.yml`: `publish` tags `v{version}` on the merge commit and publishes the four binaries, then `verify` checks what GitHub serves.

## Git

- Work lands on `develop`; every merge into `main` publishes, so its pull request moves the version past main's in `VERSION`, both plugin manifests, `plugins/crosschat/package.json` and `CHANGELOG.md`.

# Rules

## Publication

- **Every commit on `develop` or a work branch is pushed at once, unasked; no tag or release without the owner's explicit ask in that turn**; a finished task or a green check is never that ask.
- **`main` is release-only:** it moves only by merging the `develop` → `main` pull request with a merge commit after `ci` passes; `publish` tags the release, never a hand-pushed tag.
- **Nothing identifying ships:** no private brand, personal data or machine-absolute path (`/Users/…`, `/home/…`) in any tracked file; fixtures carry invented paths · guard `scripts/leak-check.sh`

## Delivery

- Write what an engine says of a chat only through the recording door.
- Wake a chat in a terminal only from its own adapter, its MCP child, its OpenCode plugin or its omp extension — Claude Code holds a frame from an unrelated process behind a dialog; only a Codex chat with no prompt yet and no adapter is woken by the join worker, through the same `waker.Deliver`.
- Every delivery path, wake, hook drain and headless turn alike, claims before it injects, then marks the message delivered or releases it; one that may have landed (`terminal.ErrUnconfirmed`) counts as delivered, never resent.
- Engine-specific Go goes into that engine's files in `internal/engine/`, behind `Engine` or an optional interface, or into its `internal/capture/{engine}.go` or `internal/transcript/{engine}.go`; reading a running process's session goes into `internal/engine/adopt.go`.
- Give a model the four tools of `internal/tools/model.go` and no other, the same in every engine; a new verb goes to the command line, and into the last line of `chats` when a model may need it.
- Give a sub-agent no tool, in any engine: Claude Code by `tool.offer` in the module, Codex by `SubAgentTeller` (an empty list, and a refusal at the call), OpenCode by the tools its message switches off, omp by registering in a main session alone · guard `tests/claude-module.test.mjs`, `internal/mcpserver/`, `internal/engine/codexsubagent_test.go`, `plugins/crosschat/*.test.mjs`
- Add nothing to an omp chat's context but those tools and the messages sent to it: the extension registers no command, skill, prompt or context message, crosschat itself passes no launch flag that changes the context, and the flags in `ompRefused` are named refusals before anything is recorded; any other flag a person passes (`-e`, `--hook`, `--config`, `--plugin-dir`) is that person's choice and passes · guard `plugins/crosschat/omp.test.mjs`, `internal/engine/omp_test.go`
- Capture drops every sub-agent event, by each engine's own sub-agent signal, and every event of a Codex thread with no rollout (`transcript_path` null: memory consolidation, a side conversation), `codex exec --ephemeral` excepted.
- A name carries no `:`, reserved for the `{link}:{chat}` address.
- `crosschat hook` exits 0 on every internal error, logging it and printing nothing — a failing hook breaks the engine's session.
- Every crosschat process is an engine's child and exits with it, the `codex-screen` wrapper that runs one Codex chat's screen and private app server and ends with them (macOS: a server whose wrapper was killed ends at the next codex-screen start) or, after a clean end in a pane it leads, becomes the program the screen left in the file `$CROSSCHAT_SCREEN_THEN` names, a command someone ran, or a worker that ends with its one job: no daemon, no listening network port (that app server listens on a unix socket); the network is used only by `ssh` to a link and by the launcher's release download.

## Data safety

- Keep every chat, session and message row: a schema change is a forward migration in `internal/registry/`.
- Run test packages through testjail and load the plugin from scratch engine homes; the operator's database, engine homes and engine config stay untouched.

## Plugin

- Credit Professor only in the manifests' `author` and `keywords`, the marketplace entries and the READMEs; tool descriptions, envelopes, hook output, doctor rows and every other text a model reads name neither Professor nor pfm.
- `plugins/crosschat/` holds what installs; Go code and its tests live outside it.
