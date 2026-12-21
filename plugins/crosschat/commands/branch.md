---
description: Forks this conversation into a new chat — `/crosschat:branch [prompt]`, optionally `--name N`, `--directory D`, `--space S`, `--home H`; asks like "branch this chat", "fork this conversation and try X there". Returns the new chat's id and where it runs.
argument-hint: "[--name N] [--directory D] [--space S] [--home H] [prompt]"
---

# Branch

Arguments: $ARGUMENTS

Run once via the Bash tool:

```
"${CLAUDE_PLUGIN_ROOT}/libexec/crosschat" branch [--name N] [--directory D] [--space S] [--home H] ['<prompt>']
```

It starts a new chat carrying this conversation so far, in its own pane where a terminal is available, else headless; this chat goes on untouched. The prompt, quoted for the shell, is the branch's first message; without one the branch waits for input. Do not pass `--chat`: with none it branches the calling chat.

Relay the new chat's id and where it runs as printed. On a non-zero exit, relay its stderr verbatim and report nothing as done.
