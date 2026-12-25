---
name: schedule
description: Arms a wake-up for this chat — repeating `/crosschat:schedule {weekly|<N>d|<duration>} [what to do]`, once `/crosschat:schedule in <delay> [what]` or `at <time> [what]`, plus `ls`, `rm <id>`; asks like "check this again weekly", "remind me in 30 days", "wake me at 09:00". Returns the schedule id and its next fire time.
---
<!-- built from commands/schedule.md by scripts/build-skills.sh; edit that file -->
The user's arguments are the text after this skill's name in their message; <user arguments> below stands for them. <skill directory> below stands for the absolute path of the folder holding this SKILL.md.

# Schedule

Arguments: <user arguments>

The command below is `"<skill directory>/../../libexec/crosschat"`, written `crosschat` here for short.

Each fire, crosschat delivers the stored prompt to this chat; when it has exited, one headless turn resumes it for that prompt (`--wake`). The chat itself stays down between fires. A one-time schedule fires once and then leaves `ls`.

## Route by the first word

- `ls`: run `crosschat schedule ls` and show its rows.
- `rm <id>`: run `crosschat schedule rm <id>` and report what it removed.
- `in <delay>`: one-time, fires once after the delay, which takes the interval forms below.
- `at <time>`: one-time, fires once at that local time: `HH:MM` (its next occurrence), `YYYY-MM-DD HH:MM` (two words), or RFC 3339.
- Anything else is an interval, repeating: `weekly`, `<N>d` (`15d`, `30d`), or a duration such as `12h`. Anything other than these is a usage error: show the argument hint and stop.

## Arm

1. Write the prompt the woken chat will receive. It may arrive weeks later, possibly after compaction, so it stands alone:
   - opens with `Schedule ({interval}):` when repeating, `Schedule (once, {delay or time}):` when one-time;
   - names the task: the words after the timing, or, when none were given, the work this chat did that the user wants redone;
   - carries every exact step to redo it: commands, paths, the files to read;
   - carries today's result as the baseline to compare against: the numbers, the date, the verdict;
   - ends with what to report: the new result next to the baseline, and what changed.
2. Arm it for this chat with its route's timing flag — `--every {interval}`, `--in {delay}` or `--at '{time}'`: `crosschat schedule set {timing flag} --wake --prompt '{prompt}'`. Quote the prompt for the shell. It prints the new id alone; a non-zero exit means nothing is armed: show its stderr and stop.
3. Read the new row from `crosschat schedule ls` and report its id, interval or `once`, next fire time and the prompt's first line.
