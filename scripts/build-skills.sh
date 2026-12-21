#!/usr/bin/env bash
# Codex serves the plugin's chat commands as plugin skills: one source, plugins/crosschat/commands/{name}.md, and
# plugins/crosschat/skills/{name}/SKILL.md built from it. A skill has no argument substitution, so $ARGUMENTS
# becomes <user arguments>, a line under the frontmatter saying what that stands for. Codex fills in no plugin-root
# variable, and its MCP client never declares crosschat/verbs, so the reload, schedule, space and branch verb tools are
# not in a Codex model's tool list: "${CLAUDE_PLUGIN_ROOT}/libexec/crosschat" becomes the launcher's path relative to
# the skill file, <skill directory>/../../libexec/crosschat, with a line saying what <skill directory> stands for.
# Usage: scripts/build-skills.sh [--check] [COMMANDS_DIR SKILLS_DIR]
#   no flag: rewrite the skills; --check: exit 1 and name each skill that differs from a fresh build.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
check=
[ "${1:-}" = --check ] && { check=1; shift; }
from=${1:-$root/plugins/crosschat/commands}
to=${2:-$root/plugins/crosschat/skills}

if [ ! -d "$from" ]; then
  [ -z "$check" ] || { echo "build-skills: $from absent, skills check skipped"; exit 0; }
  echo "build-skills: $from is missing" >&2; exit 1
fi

note="The user's arguments are the text after this skill's name in their message; <user arguments> below stands for them. <skill directory> below stands for the absolute path of the folder holding this SKILL.md."
launcher='${CLAUDE_PLUGIN_ROOT}/libexec/crosschat'
relative='<skill directory>/../../libexec/crosschat'
render() { # file: the skill text of one command
  awk -v src="commands/$(basename "$1")" -v note="$note" -v name="$(basename "$1" .md)" -v launcher="$launcher" -v relative="$relative" '
    NR == 1 && $0 != "---" { print "build-skills: " src " has no frontmatter" > "/dev/stderr"; bad = 1; exit 1 }
    NR == 1 { print; print "name: " name; infront = 1; next }
    infront && /^description:/ { desc = 1 }
    infront && /^(name|argument-hint):/ { next }
    infront && $0 == "---" { infront = 0; print; print "<!-- built from " src " by scripts/build-skills.sh; edit that file -->"; print note; next }
    { gsub(/\$ARGUMENTS/, "<user arguments>")
      out = ""; while ((i = index($0, launcher)) > 0) { out = out substr($0, 1, i - 1) relative; $0 = substr($0, i + length(launcher)) }
      print out $0 }
    END { if (!bad && !desc) { print "build-skills: " src " has no description" > "/dev/stderr"; exit 1 } }
  ' "$1"
}

failed=0
want=()
for f in "$from"/*.md; do
  [ -e "$f" ] || { echo "build-skills: $from holds no command" >&2; exit 1; }
  name=$(basename "$f" .md)
  want+=("$name")
  text=$(render "$f") || exit 1
  out=$to/$name/SKILL.md
  if [ -n "$check" ]; then
    [ -f "$out" ] && [ "$(cat "$out")" = "$text" ] || { echo "build-skills: $out differs from a fresh build"; failed=1; }
  else
    mkdir -p "$to/$name"
    printf '%s\n' "$text" >"$out"
  fi
done
# A skill whose command is gone is stale.
for d in "$to"/*/; do
  [ -d "$d" ] || continue
  n=$(basename "$d")
  if ! printf '%s\n' "${want[@]}" | grep -qx -- "$n"; then
    if [ -n "$check" ]; then echo "build-skills: $d has no command"; failed=1; else rm -rf "${d%/}"; fi
  fi
done
exit $failed
