# crosschat — one record of every Claude Code, Codex and OpenCode chat, and messages between them

A message starts a turn in a live chat on this machine: a double delivery spends a turn nobody asked for, a lost one drops a request. The registry is the only record of every chat ever seen.

Where Vocabulary or Runtime disagrees with the code on a path, command or convention, follow the code and name each mismatch in your reply; `# Rules` binds regardless.

# Vocabulary

- binary: command dispatch · `cmd/crosschat/`
- chat: one main session of Claude Code, Codex or OpenCode, its chat id kept across `/clear`, compaction and resume, with a chain of every engine session id it had; a sub-agent is never a chat · `internal/registry/`
- registry: the SQLite database of every chat, its session chain and its mailbox; an older schema migrates forward on open, a newer one is an error naming both numbers · `internal/registry/`
- state: `${CROSSCHAT_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/crosschat}`, holding `crosschat.db` · `internal/paths/`
- recording door: `registry.Record`, the one writer of the `chat` and `session` tables; every capture path maps its input to one event and records it there · `internal/registry/`
- reap: closes a running chat whose host is gone as `lost` and frees a stale claim; every reader runs it first · `internal/registry/`
- host: the engine process a chat runs in, known by pid and start time · `internal/proc/`
- address: text resolving to exactly one chat — name, `name#{hex}`, chat-id prefix or engine session id; ambiguous, unknown and unreadable registry are three distinct errors · `internal/address/`
- engine: the `Engine` interface, one file per engine (`claude`, `codex`, `opencode`), looked up only through `engine.For` · `internal/engine/`
- capture: hook stdin, and the OpenCode plugin's lines to `watch`, mapped to recording-door events · `internal/capture/`
- claim: the atomic mark that hands one delivery path a message, making delivery exactly-once · `internal/registry/`
- wake: the receiver's own adapter injecting its claimed mail — Claude Code's per-session socket written by its MCP child, `codex queue` run by its MCP child, OpenCode's `client.session.promptAsync` in its plugin; no terminal multiplexer · `internal/engine/`
- waker: the per-host claim-and-wake loop, inside `crosschat mcp` for Claude Code and Codex, inside `crosschat watch` for OpenCode · `internal/waker/`
- hook drain: the claim at session start, prompt and turn end, handed over in the hook's output; catches what the wake missed and mail for a chat that was not running · `internal/capture/`
- envelope: a delivered message's text, the body plus one line naming the sender and how to reply · `internal/envelope/`
- tools: `ls`, `status`, `last`, `call`, `whoami`, `name`, one implementation behind the MCP server, the CLI and OpenCode's native tools · `internal/tools/`
- MCP server: `crosschat mcp --engine {claude|codex}` over stdio; OpenCode has none · `internal/mcpserver/`
- CLI: verbs, rendering and the internal entries `hook`, `mcp`, `watch`, `tool` · `internal/cli/`
- doctor: one `{ok|WARN|FAIL} {check}: {text}[ — fix: {fix}]` row per check, exit 1 on any WARN or FAIL · `internal/doctor/`, `plugins/crosschat/libexec/doctor`
- testjail: isolated home, state and environment per test package · `internal/testjail/`
- plugin: the installable directory — Claude Code and Codex manifests and hooks, the Codex MCP entry, the OpenCode plugin, launcher, doctor script, release checksums · `plugins/crosschat/`
- launcher: installs a checksum-verified versioned binary into `${CROSSCHAT_HOME:-$HOME/.local/share/crosschat}/bin/{version}/`, behind a stable `crosschat` link beside the version directories; with `CROSSCHAT_BIN` set it execs that local build instead · `plugins/crosschat/libexec/crosschat`
- marketplace: the Claude Code and Codex plugin listings · `.claude-plugin/marketplace.json`, `.agents/plugins/marketplace.json`
- leak gate: the identifying-content scan over tracked files; its private terms come from `$LEAK_TERMS`, else the gitignored `leak-terms.txt` beside it, and no terms is a failure · `scripts/leak-check.sh`
- release: version and checksum gates, reproducible assets · `scripts/release-check.sh`, `scripts/build-release.sh`
- live proof: real engine sessions in private tmux servers, a message crossing every engine pair and back · `scripts/live-proof.sh`
- CI: the pull-request checks, the on-demand check and the publish on merge · `.github/workflows/`

# Runtime

## Local

- Checks run on the host from the module root, testjail isolating every test package; narrowest: `go test ./internal/{package} -run {Test}`; while building: `go build ./... && go vet ./... && go test ./...`; done-gate: `make check`, the leak gate last.
- Live tier, outside `make check`: `scripts/live-proof.sh {claude|codex|opencode|matrix}`; it leaves no session behind.
- Local build: `go build -o crosschat ./cmd/crosschat` (gitignored); the launcher runs it under `CROSSCHAT_BIN={repo}/crosschat`.
- Claude Code loads the plugin unpublished with `claude --plugin-dir {repo}/plugins/crosschat`.
- OpenCode loads it with `OPENCODE_CONFIG_CONTENT='{"plugin":["file://{repo}/plugins/crosschat/opencode.js"]}'`.
- Codex loads it from a scratch `CODEX_HOME` whose `config.toml` holds `[mcp_servers.crosschat]` with `default_tools_approval_mode = "approve"` and whose `hooks.json` holds the four hooks, started with `--dangerously-bypass-hook-trust`; the operator's `auth.json` is copied in at mode 0600 and removed with the scratch home.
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

- **No push, tag or release without the owner's explicit ask in that turn**; a finished task or a green check is never that ask.
- **`main` is release-only:** it moves only by merging the `develop` → `main` pull request with a merge commit after `ci` passes; `publish` tags the release, never a hand-pushed tag.
- **Nothing identifying ships:** no private brand, personal data or machine-absolute path (`/Users/…`, `/home/…`) in any tracked file; fixtures carry invented paths · guard `scripts/leak-check.sh`

## Delivery

- Write a chat's facts only through the recording door.
- Wake a message only from the receiver's own adapter, its MCP child or its OpenCode plugin — Claude Code holds a frame from an unrelated process behind a dialog.
- Every delivery path, wake and hook drain alike, claims before it injects, then marks the message delivered or releases it.
- Engine-specific Go goes into that engine's file in `internal/engine/`, behind `Engine`, or into its `internal/capture/{engine}.go`.
- Capture drops every sub-agent event, by each engine's own sub-agent signal.
- A name carries no `:`, reserved for pfm's `{link}:{chat}` machine prefix.
- `crosschat hook` exits 0 on every internal error, logging it and printing nothing — a failing hook breaks the engine's session.
- Every crosschat process is a child of an engine process and exits with it: no daemon, no listening port, no network use.

## Data safety

- Keep every registry row: a schema change is a forward migration in `internal/registry/`.
- Run test packages through testjail and load the plugin from scratch engine homes; the operator's database, engine homes and engine config stay untouched.

## Plugin

- Credit Professor only in the manifests' `author` and `keywords`, the marketplace entries and the READMEs; tool descriptions, envelopes, hook output, doctor rows and every other text a model reads name neither Professor nor pfm.
- `plugins/crosschat/` holds what installs; Go code and its tests live outside it.
