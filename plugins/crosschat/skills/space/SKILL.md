---
name: space
description: Moves this chat to a terminal workspace — `/crosschat:space <name>` joins the named space and keeps it there, bare `/crosschat:space` returns it to its project space; asks like "move this chat to glass", "group this chat under X". Returns the command's one output line.
---
<!-- built from commands/space.md by scripts/build-skills.sh; edit that file -->
The user's arguments are the text after this skill's name in their message; <user arguments> below stands for them. <skill directory> below stands for the absolute path of the folder holding this SKILL.md.

# Space

Arguments: <user arguments>

A new chat is born in the space it was started from, else its folder-derived project space. This command moves a chat into a space or back out. A chat stays in its space through reload and resume, and listings group it under the space's name.

## Run

- `<name>`: run `"<skill directory>/../../libexec/crosschat" space '<name>'`, the name quoted for the shell. It records the space for this chat and moves this chat's pane into the terminal workspace of that name, creating it when missing.
- No argument: run `"<skill directory>/../../libexec/crosschat" space`. It clears the space and returns the chat to its project space.

Relay the command's one output line as printed. A chat with no terminal pane exits 9 and says so. On a non-zero exit, relay its stderr verbatim and report nothing as done.
