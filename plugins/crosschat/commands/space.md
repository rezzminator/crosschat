---
description: Moves this chat to a terminal workspace — `/crosschat:space <name>` joins the named space and keeps it there, bare `/crosschat:space` returns it to its project space; asks like "move this chat to glass", "group this chat under X". Returns the command's one output line.
argument-hint: "[name]"
---

# Space

Arguments: $ARGUMENTS

A new chat is born in the space it was started from, else its folder-derived project space. This command moves a chat into a space or back out. A chat stays in its space through reload and resume, and listings group it under the space's name.

## Run

- `<name>`: run `"${CLAUDE_PLUGIN_ROOT}/libexec/crosschat" space '<name>'`, the name quoted for the shell. It records the space for this chat and moves this chat's pane into the terminal workspace of that name, creating it when missing.
- No argument: run `"${CLAUDE_PLUGIN_ROOT}/libexec/crosschat" space`. It clears the space and returns the chat to its project space.

Relay the command's one output line as printed. A chat with no terminal pane exits 9 and says so. On a non-zero exit, relay its stderr verbatim and report nothing as done.
