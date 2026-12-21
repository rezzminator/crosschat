#!/usr/bin/env bash
# Live proof: real Claude Code, Codex and OpenCode sessions, each under its own private tmux server, sharing one
# scratch crosschat state; asserts on the registry database itself.
# Usage: scripts/live-proof.sh {claude|codex|opencode|matrix}
#   one engine: start it, send it a message from the shell, wait for its answer.
#   matrix: all three; every ordered engine pair sends a ping that the receiver answers back through crosschat;
#   one busy receiver per engine; one ended Codex receiver gets its mail queued and delivered on resume.
# Env: LIVE_PROOF_DIR (default /tmp/crosschat/live-proof/{run}), CLAUDE_CHAT (the chat-experiment driver),
#   CODEX_BIN, OPENCODE_BIN, CODEX_MODEL, OPENCODE_MODEL, CLAUDE_MODEL, LIVE_PROOF_KEEP=1 keeps the scratch dir.
# Exit 0 when every check passed; 1 names each failed check; every session is stopped on every exit path.
set -euo pipefail
[ "${BASH_VERSINFO[0]}" -ge 4 ] || { echo "live-proof: needs bash 4 or later (associative arrays)" >&2; exit 1; }

repo=$(cd "$(dirname "$0")/.." && pwd)
mode=${1:-matrix}
case $mode in claude|codex|opencode|matrix) ;; *) sed -n '4,7p' "$0" >&2; exit 2 ;; esac

run=$(date -u +%Y%m%dT%H%M%SZ)-$$
root=${LIVE_PROOF_DIR:-/tmp/crosschat/live-proof/$run}
claude_chat=${CLAUDE_CHAT:-$HOME/.claude/skills/chat-experiment/scripts/claude-chat.sh}
codex_bin=${CODEX_BIN:-/opt/homebrew/bin/codex}
opencode_bin=${OPENCODE_BIN:-$HOME/.opencode/bin/opencode}
claude_model=${CLAUDE_MODEL:-haiku}
codex_model=${CODEX_MODEL:-gpt-5.6-luna}
opencode_model=${OPENCODE_MODEL:-opencode/deepseek-v4.1-flash-free}

mkdir -p "$root/state"
root=$(cd "$root" && pwd -P)
state=$root/state
db=$state/crosschat.db
tag=lp$$
failures=0
log() { printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$root/proof.log"; }
pass() { log "PASS $*"; }
fail() { log "FAIL $*"; failures=$((failures + 1)); }

for tool in tmux sqlite3 jq git go; do command -v "$tool" >/dev/null || { echo "live-proof: $tool is not on PATH" >&2; exit 1; }; done

log "building the binary into $root/bin"
go -C "$repo" build -o "$root/bin/crosschat" ./cmd/crosschat
bin=$root/bin/crosschat
export CROSSCHAT_STATE=$state CROSSCHAT_BIN=$bin PLUGIN_LOG_DIR=$root/logs

q() { sqlite3 -cmd '.timeout 5000' "$db" "$1" 2>/dev/null || true; }
# poll SECONDS SQL: wait until SQL returns a non-empty, non-zero first value.
poll() {
  local deadline=$((SECONDS + $1)) v
  while [ $SECONDS -lt "$deadline" ]; do
    v=$(q "$2")
    if [ -n "$v" ] && [ "$v" != 0 ]; then printf '%s\n' "$v"; return 0; fi
    sleep 2
  done
  return 1
}
sqlq() { printf "'%s'" "${1//\'/\'\'}"; }

# ---- sessions: start, type, stop, one function set per engine ----
declare -A sock name ws
started=()

type_in() { # engine text
  tmux -L "${sock[$1]}" send-keys -t chat -l "$2"
  sleep 1
  tmux -L "${sock[$1]}" send-keys -t chat Enter
}

start_claude() {
  ws[claude]=$root/claude/ws
  # --setting-sources project drops the user's settings, so the bypass-mode warning would take the first Enter as "exit".
  CHAT_EXPERIMENT_SETTINGS='{"skipDangerousModePermissionPrompt":true}' \
  CHAT_EXPERIMENT_ENV=$(printf 'CROSSCHAT_BIN=%s\nCROSSCHAT_STATE=%s\nPLUGIN_LOG_DIR=%s' "$bin" "$state" "$root/logs") \
    "$claude_chat" start "$root/claude" -- --model "$claude_model" --permission-mode bypassPermissions \
    --setting-sources project --plugin-dir "$repo/plugins/crosschat" >>"$root/proof.log" 2>&1
  sock[claude]=$(jq -r .socket "$root/claude/run.json")
  ws[claude]=$(cd "${ws[claude]}" && pwd -P)
  started+=(claude)
}

start_codex() { # [resume THREAD]
  local d=$root/codex home=$root/codex/enginehome
  mkdir -p "$d/ws" "$home"
  [ -d "$d/ws/.git" ] || git -C "$d/ws" init -q
  ws[codex]=$(cd "$d/ws" && pwd -P)
  if [ ! -f "$home/config.toml" ]; then
    install -m 600 "$HOME/.codex/auth.json" "$home/auth.json"
    cat >"$home/config.toml" <<EOF
model = "$codex_model"
model_reasoning_effort = "low"
approval_policy = "never"
check_for_update_on_startup = false
sandbox_mode = "workspace-write"

[projects."${ws[codex]}"]
trust_level = "trusted"

[mcp_servers.crosschat]
command = "$bin"
args = ["mcp", "--engine", "codex"]
default_tools_approval_mode = "approve"
env = { CROSSCHAT_STATE = "$state", PLUGIN_LOG_DIR = "$root/logs" }
# As the shipped plugins/crosschat/mcp.json: Codex starts an MCP server with only its default variables.
env_vars = ["CODEX_HOME"]
EOF
    local h='{"type":"command","command":"'"$bin"' hook codex","timeout":10}'
    printf '{"hooks":{"SessionStart":[{"hooks":[%s]}],"UserPromptSubmit":[{"hooks":[%s]}],"Stop":[{"hooks":[%s]}],"SessionEnd":[{"hooks":[%s]}]}}\n' \
      "$h" "$h" "$h" "$h" >"$home/hooks.json"
  fi
  sock[codex]=lp-codex-$$
  cat >"$d/launch.sh" <<EOF
#!/bin/bash
cd ${ws[codex]} || exit 1
exec env -i HOME=$HOME PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  CODEX_HOME=$home CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs \\
  $codex_bin --disable memories --dangerously-bypass-hook-trust ${*}
EOF
  chmod +x "$d/launch.sh"
  tmux -L "${sock[codex]}" new-session -d -s chat -x 200 -y 50 "$d/launch.sh"
  started+=(codex)
}

start_opencode() {
  local d=$root/opencode
  mkdir -p "$d/ws"
  [ -d "$d/ws/.git" ] || git -C "$d/ws" init -q
  ws[opencode]=$(cd "$d/ws" && pwd -P)
  sock[opencode]=lp-opencode-$$
  cat >"$d/launch.sh" <<EOF
#!/bin/bash
cd ${ws[opencode]} || exit 1
exec env -i HOME=$HOME PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  CROSSCHAT_BIN=$bin CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs \\
  OPENCODE_CONFIG_CONTENT='{"plugin":["file://$repo/plugins/crosschat/opencode.js"]}' \\
  $opencode_bin -m $opencode_model
EOF
  chmod +x "$d/launch.sh"
  tmux -L "${sock[opencode]}" new-session -d -s chat -x 200 -y 50 "$d/launch.sh"
  started+=(opencode)
}

stop_all() {
  local e
  for e in "${started[@]}"; do
    case $e in
      claude) "$claude_chat" stop "$root/claude" >>"$root/proof.log" 2>&1 || log "claude stop reported a failure" ;;
      *) tmux -L "${sock[$e]}" kill-server 2>/dev/null || true ;;
    esac
  done
  started=()
  sleep 3
  local left
  left=$(ps -eo pid=,args= | grep -F "$root" | grep -v grep || true)
  if [ -n "$left" ]; then fail "processes still hold $root: $left"; else pass "no process left holding $root"; fi
  [ -n "${LIVE_PROOF_KEEP:-}" ] || rm -f "$root/codex/enginehome/auth.json"
}
trap 'stop_all; log "scratch kept at $root"' EXIT

# chat_of engine: the running chat recorded for this engine's workspace.
chat_of() {
  q "select chat_id from chat where engine='$1' and directory=$(sqlq "${ws[$1]}") and state!='ended' order by updated_at desc limit 1"
}

# boot engine: first prompt, find its chat, name it lp{pid}-{engine}.
boot() {
  local e=$1 id sid
  sleep 8
  type_in "$e" "Reply with the single word ready."
  if ! id=$(poll 180 "select chat_id from chat where engine='$e' and directory=$(sqlq "${ws[$e]}") and state!='ended' and last_answer_at>0 limit 1"); then
    fail "$e: no chat recorded with an answer within 180 s (pane: $(tmux -L "${sock[$e]}" capture-pane -p -t chat 2>/dev/null | tail -5 | tr '\n' '|'))"
    return 1
  fi
  sid=$(q "select session_id from chat where chat_id=$(sqlq "$id")")
  name[$e]=$tag-$e
  "$bin" name "${name[$e]}" --chat "$sid" >>"$root/proof.log" 2>&1 || { fail "$e: naming the chat failed"; return 1; }
  pass "$e: chat $id recorded, named ${name[$e]}"
}

delivered() { # sql-like-pattern seconds [extra-where]
  poll "${2:-180}" "select message_id from message where body like $(sqlq "%$1%") and delivered_at>0 ${3:-} limit 1" >/dev/null
}
chat_named() { q "select chat_id from chat where name=$(sqlq "$1")"; }

shell_round_trip() { # engine
  local e=$1 word=SHELL-OK-$e-$$
  "$bin" call "${name[$e]}" "Answer with exactly the word $word and nothing else." >>"$root/proof.log" 2>&1 || { fail "$e: shell call refused"; return; }
  if delivered "$word" 120 && poll 180 "select 1 from chat where name=$(sqlq "${name[$e]}") and last_answer like $(sqlq "%$word%")" >/dev/null; then
    pass "$e: shell message delivered and answered"
  else
    fail "$e: shell message not delivered or not answered ($(q "select delivered_at, attempts, failed_reason from message where body like $(sqlq "%$word%")"))"
  fi
}

pair() { # sender receiver
  local a=$1 b=$2 ping=PING-$1-$2-$$ pong=PONG-$2-$1-$$
  local body="$ping. Reply now: use your crosschat call tool to send the chat named ${name[$a]} the message $pong, then end your turn."
  type_in "$a" "Use your crosschat call tool (not a shell command) exactly once, with to=\"${name[$b]}\" and message=\"$body\". Do not wait for an answer. Then end your turn with the word sent."
  if delivered "$ping" 180; then pass "$a -> $b: ping delivered"; else fail "$a -> $b: ping not delivered ($(q "select from_chat, delivered_at, attempts, failed_reason from message where body like $(sqlq "%$ping%")"))"; return; fi
  # The ping's body names the pong word too: the pong is the message sent by b to a.
  if delivered "$pong" 240 "and from_chat=$(sqlq "$(chat_named "${name[$b]}")") and to_chat=$(sqlq "$(chat_named "${name[$a]}")")"; then pass "$b -> $a: pong delivered back"; else fail "$b -> $a: pong not delivered back"; fi
  # Let both turns finish before the next pair.
  local t=$SECONDS
  while [ $((SECONDS - t)) -lt 120 ] && [ -n "$(q "select 1 from chat where name in ($(sqlq "${name[$a]}"),$(sqlq "${name[$b]}")) and state='busy'")" ]; do sleep 3; done
}

busy() { # engine
  local e=$1 word=BUSYSEEN-$e-$$
  type_in "$e" "Run the shell command: sleep 30 . Then answer with the word slept."
  if ! poll 60 "select 1 from chat where name=$(sqlq "${name[$e]}") and state='busy'" >/dev/null; then fail "$e: never recorded busy"; return; fi
  "$bin" call "${name[$e]}" "While or after your current task, answer with the word $word." >>"$root/proof.log" 2>&1
  if delivered "$word" 120; then pass "$e: message to a busy chat delivered"; else fail "$e: message to a busy chat not delivered"; return; fi
  if poll 240 "select 1 from chat where name=$(sqlq "${name[$e]}") and (last_answer like $(sqlq "%$word%") or last_prompt like $(sqlq "%$word%"))" >/dev/null; then
    pass "$e: busy chat took the message as input"
  else
    fail "$e: busy chat never showed the message in a prompt or answer"
  fi
}

ended_codex() {
  local word=RESUMED-codex-$$ sid
  sid=$(q "select session_id from chat where name=$(sqlq "${name[codex]}")")
  type_in codex "/quit"
  if ! poll 60 "select 1 from chat where name=$(sqlq "${name[codex]}") and state='ended'" >/dev/null; then
    tmux -L "${sock[codex]}" kill-server 2>/dev/null || true
    poll 30 "select 1 from chat where name=$(sqlq "${name[codex]}") and state='ended'" >/dev/null || { fail "codex: chat never recorded ended"; return; }
  fi
  tmux -L "${sock[codex]}" kill-server 2>/dev/null || true
  "$bin" call "${name[codex]}" "Answer with the word $word." >>"$root/proof.log" 2>&1
  sleep 10
  if [ "$(q "select delivered_at from message where body like $(sqlq "%$word%")")" = 0 ]; then pass "codex: mail to an ended chat stays queued"; else fail "codex: mail to an ended chat was not queued"; fi
  start_codex resume "$sid"
  if delivered "$word" 180 && poll 180 "select 1 from chat where name=$(sqlq "${name[codex]}") and last_answer like $(sqlq "%$word%")" >/dev/null; then
    pass "codex: queued mail delivered and answered after resume"
  else
    fail "codex: queued mail not delivered after resume ($(q "select delivered_at, attempts, failed_reason from message where body like $(sqlq "%$word%")"))"
  fi
}

engines=(claude codex opencode)
[ "$mode" = matrix ] || engines=("$mode")
for e in "${engines[@]}"; do "start_$e"; done
for e in "${engines[@]}"; do boot "$e" || true; done
for e in "${engines[@]}"; do [ -n "${name[$e]:-}" ] && shell_round_trip "$e"; done

if [ "$mode" = matrix ]; then
  listed=$("$bin" ls --all --json 2>>"$root/proof.log" | jq -r '[.chats[] | select(.name | startswith("'"$tag"'")) | .engine] | sort | unique | join(",")' || true)
  [ "$listed" = "claude,codex,opencode" ] && pass "crosschat ls lists all three engines" || fail "crosschat ls lists engines '$listed'"
  for a in claude codex opencode; do
    for b in claude codex opencode; do
      [ "$a" = "$b" ] || [ -z "${name[$a]:-}" ] || [ -z "${name[$b]:-}" ] || pair "$a" "$b"
    done
  done
  for e in claude codex opencode; do [ -n "${name[$e]:-}" ] && busy "$e"; done
  [ -n "${name[codex]:-}" ] && ended_codex
  # The Claude session shares the operator's config dir, so doctor also sees the operator's own sessions without
  # crosschat: that one row may warn, as long as it names no session of this run.
  report=$("$bin" doctor 2>&1 || true)
  printf '%s\n' "$report" >>"$root/proof.log"
  bad=$(grep -E '^(WARN|FAIL) ' <<<"$report" | grep -v '^WARN missing claude sessions: ' || true)
  own=$(jq -r '.session // empty' "$root/claude/run.json" 2>/dev/null || true)
  if [ -n "$own" ] && grep -q "^WARN missing claude sessions: .*$own" <<<"$report"; then
    bad+=$'\n'"this run's claude session $own is not recorded"
  fi
  [ -z "$bad" ] && pass "doctor clean" || fail "doctor: $(tr '\n' '|' <<<"$bad")"
fi

log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
if [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
log "live proof FAILED: $failures check(s) ($mode)"
exit 1
