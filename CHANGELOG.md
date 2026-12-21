# Changelog

Every release of crosschat. Versions follow [semantic versioning](https://semver.org); each release is the `main` commit tagged `v<version>`, with a GitHub release.

## [0.1.0] — Unreleased

### Added

- One record of every Claude Code, Codex and OpenCode chat on the machine: engine, session id, folder, name, state, last prompt and last answer, read with `crosschat ls`, `status` and `last`.
- Messages between chats of different engines with no terminal multiplexer: `call` delivers the text to the receiving chat, which starts a turn on its own, and `wait` returns its answer.
- The tools `ls`, `status`, `last`, `call`, `whoami` and `name`, as an MCP server for Claude Code and Codex and as native tools for OpenCode.
- `crosschat doctor`, one health line per check.
- No daemon, no listening port and no network use: every crosschat process is a child of an engine process and exits with it.
