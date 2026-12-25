---
name: branch
description: Forks this conversation into a new chat — `/crosschat:branch [prompt]`, optionally `--name N`, `--directory D`, `--space S`, `--home H`, `--bin PATH`, `--env K=V`, engine arguments after `--`; asks like "branch this chat", "fork this conversation and try X there". Returns the new chat's id and where it runs.
---
<!-- built from commands/branch.md by scripts/build-skills.sh; edit that file -->
The user's arguments are the text after this skill's name in their message; <user arguments> below stands for them. <skill directory> below stands for the absolute path of the folder holding this SKILL.md.

# Branch

Arguments: <user arguments>

Run once via the Bash tool:

```
"<skill directory>/../../libexec/crosschat" branch [--name N] [--directory D] [--space S] [--home H] [--bin PATH] [--env K=V]... ['<prompt>'] [-- <engine args>]
```

It starts a new chat carrying this conversation so far, in its own pane where a terminal is available, else headless; this chat goes on untouched. The prompt, quoted for the shell, is the branch's first message; without one the branch waits for input. The branch inherits how this chat was launched; `--bin` and the arguments after `--` replace the engine binary and its extra arguments, `--env` sets or overrides single variables. Do not pass `--chat`: with none it branches the calling chat.

Relay the new chat's id and where it runs as printed. On a non-zero exit, relay its stderr verbatim and report nothing as done.
