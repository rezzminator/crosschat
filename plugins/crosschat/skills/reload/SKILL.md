---
name: reload
description: 'USER-ONLY — never run this without the user''s permission. usage: crosschat reload [--home H] [--model M] [--effort E] [--env K=V]... [--bin PATH] [--new] [--force] [--then "prompt"]; --force reboots over running sub-agents and background shells, stopping them'
---
<!-- built from commands/reload.md by scripts/build-skills.sh; edit that file -->
The user's arguments are the text after this skill's name in their message; <user arguments> below stands for them. <skill directory> below stands for the absolute path of the folder holding this SKILL.md.

# `/crosschat:reload [--home H] [--model M] [--effort E] [--env K=V]... [--bin PATH] [--new] [--force] [--then "<prompt>"]` — reboot this chat in place

Arguments: <user arguments>

Run this ONCE via the Bash tool — and make it your LAST action, the chat is about to exit:

```
"<skill directory>/../../libexec/crosschat" reload [--home H] [--model M] [--effort E] [--env K=V]... [--bin PATH] [--new] [--force] [--then "<prompt>"]
```

**Never reload while a sub-agent is running.** The reboot stops every sub-agent, workflow and
background shell in flight, with no recovery. The reload waits for this chat to go idle first;
pass `--force` only when the user has explicitly told you to kill running work. A reload is also
refused while the chat's input holds a typed draft; `--force` reloads over it and the draft is lost.

**Every setting has a flag. There are no positional arguments.** Whatever words the request
used, map them to a flag first:

| the request says | pass |
| --- | --- |
| "other account", "switch homes", "use the work config" | `--home <that engine home directory>` |
| "then continue with X" | `--then "X"` |
| "reload as <model>", "reload on opus" | `--model <model>` |
| "high effort", "think harder", "low effort" | `--effort high` / `--effort low` |
| "with VAR set", "cache 5m" (an engine setting carried by environment) | `--env KEY=VALUE` |
| "with the other build of the engine", another engine binary | `--bin <path to the binary>` |
| "fresh", "new conversation", "start over here" | `--new` |
| "kill everything", "force", "even with agents running" | `--force` |
| nothing in particular | no flags at all |

`crosschat reload cache off` is not a call — there are no positional words, and the command
refuses them. If a rejection ever comes back, read the flag it names rather than reshuffling the
words.

**Do not pass `--chat`.** With no `--chat`, the command finds the CALLING chat by itself.
`--chat` exists only to reboot a DIFFERENT chat from outside it, which is not what this command is for.

With no flags, the current engine home is preserved. When only `--model` or `--effort` is given
and the running chat can change them in place, it does so without a reboot; otherwise the chat
exits and reboots in the same pane, resuming the same session under the new settings. With
`--then`, the prompt is queued as a message for the reborn chat. A chat with no terminal pane
cannot be rebooted in place: the command exits 9 and says so.

After running it, reply with ONE short line and END YOUR TURN immediately: the reboot waits for
your turn to end.

## Fresh conversation — `/crosschat:reload --new`

`--new` reboots into a NEW session in the same pane, home and directory — the old conversation
is untouched, recorded as replaced, and stays resumable. Pairs with `--then`: reboot fresh and
hand the reborn chat its first prompt.

## Model and effort — `/crosschat:reload --model M --effort E`

Both pin what the reborn chat runs with; neither changes the conversation. `--model` takes the
engine's own model name; `--effort` the engine's own effort level. Omit either and the chat keeps
what it is running now.

## Reloading onto another home (limit rescue)

When the user sends you to another account because the current one's usage limit is nearly
exhausted and work remains:

1. **Land in-flight work first**: every sub-agent returned, every workflow and background task
   finished or checkpointed.
2. **Pick the other account's engine home directory** the user named.
3. **Reload with a baton prompt**:
   `"<skill directory>/../../libexec/crosschat" reload --home <other home> --then "Continue: <what you were doing + the next concrete step>"`
4. One short line to the user (which account you moved to and why), end turn. The reborn you
   reads the `--then` prompt and continues on the fresh account's budget.
