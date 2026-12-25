#!/usr/bin/env bash
# Live proof: real Claude Code, Codex and OpenCode sessions, each under its own private tmux server, sharing one
# scratch crosschat state; asserts on the registry database itself.
# Usage: scripts/live-proof.sh {claude|codex|opencode|matrix|lifecycle|lifecycle-codex|lifecycle-opencode|messaging|module|join|full}
#   one engine: start it, send it a message from the shell, wait for its answer.
#   matrix: all three; every ordered engine pair sends a ping that the receiver answers back through crosschat;
#   one busy receiver per engine; one ended Codex receiver gets its mail queued and delivered on resume.
#   lifecycle: Claude Code chats crosschat itself starts, shows, drives, reloads, forks and stops, in a tmux server
#   of its own and headless, then the same on Codex (lifecycle-codex runs only that; lifecycle-opencode runs only the OpenCode one: a pane chat with the plugin, named,
#   asked for a permission, interrupted, killed, then a headless chat, its branch and its open in a window). module: a Claude Code pane chat with function hooks on, renamed, retuned, interrupted
#   and stopped by the plugin's hooks module. messaging: call --then, ask, watch, schedule and status --summary/--ask on a headless Claude Code chat. full: matrix, then lifecycle, then messaging, then module, then join.
#   join: a Claude Code and a Codex chat started before crosschat is installed in their homes, found, messaged and joined.
# Env: LIVE_PROOF_DIR (default /tmp/crosschat/live-proof/{run}), CLAUDE_CHAT (the chat-experiment driver),
#   CODEX_BIN, OPENCODE_BIN, CODEX_MODEL, OPENCODE_MODEL, CLAUDE_MODEL, LIVE_PROOF_KEEP=1 keeps the scratch dir.
# Exit 0 when every check passed; 1 names each failed check; every session is stopped on every exit path.
set -euo pipefail
[ "${BASH_VERSINFO[0]}" -ge 4 ] || { echo "live-proof: needs bash 4 or later (associative arrays)" >&2; exit 1; }

repo=$(cd "$(dirname "$0")/.." && pwd)
mode=${1:-matrix}
case $mode in claude|codex|opencode|matrix|lifecycle|lifecycle-codex|lifecycle-opencode|messaging|module|join|full) ;; *) sed -n '4,14p' "$0" >&2; exit 2 ;; esac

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

# codex_home_setup HOME WORKSPACE: a scratch CODEX_HOME holding a copy of the operator's login (mode 0600, removed with the run),
# the crosschat MCP door and the five hooks, WORKSPACE trusted.
codex_home_setup() {
  local home=$1 wsdir=$2
  [ ! -f "$home/config.toml" ] || return 0
  mkdir -p "$home"
  install -m 600 "$HOME/.codex/auth.json" "$home/auth.json"
  cat >"$home/config.toml" <<EOF
model = "$codex_model"
model_reasoning_effort = "low"
approval_policy = "never"
check_for_update_on_startup = false
sandbox_mode = "workspace-write"

[projects."$wsdir"]
trust_level = "trusted"

[mcp_servers.crosschat]
command = "$bin"
args = ["mcp", "--engine", "codex"]
default_tools_approval_mode = "approve"
env = { CROSSCHAT_STATE = "$state", PLUGIN_LOG_DIR = "$root/logs" }
# As the shipped plugins/crosschat/mcp.json: Codex starts an MCP server with only its default variables.
env_vars = ["CODEX_HOME"]
EOF
  local h='{"type":"command","command":"'"$bin"' hook codex","timeout":10}' e out=
  for e in SessionStart UserPromptSubmit PermissionRequest Stop SessionEnd; do out+="${out:+,}\"$e\":[{\"hooks\":[$h]}]"; done
  printf '{"hooks":{%s}}\n' "$out" >"$home/hooks.json"
}

start_codex() { # [resume THREAD]
  local d=$root/codex home=$root/codex/enginehome
  mkdir -p "$d/ws" "$home"
  [ -d "$d/ws/.git" ] || git -C "$d/ws" init -q
  ws[codex]=$(cd "$d/ws" && pwd -P)
  codex_home_setup "$home" "${ws[codex]}"
  sock[codex]=lp-codex-$$
  cat >"$d/launch.sh" <<EOF
#!/bin/bash
cd ${ws[codex]} || exit 1
exec env -i HOME=$HOME PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  CODEX_HOME=$home CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs TMUX=\$TMUX TMUX_PANE=\$TMUX_PANE \\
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
      claude) [ ! -f "$root/claude/run.json" ] && tmux -L "${sock[claude]}" kill-server 2>/dev/null || "$claude_chat" stop "$root/claude" >>"$root/proof.log" 2>&1 || log "claude stop reported a failure" ;;
      *) tmux -L "${sock[$e]}" kill-server 2>/dev/null || true ;;
    esac
  done
  started=()
  tmux -S "$root/tmux.sock" kill-server 2>/dev/null || true
  # a kill's finisher (`work finish`) and a schedule runner leave within a few seconds
  local left i
  for i in $(seq 1 15); do
    sleep 1
    left=$(ps -eo pid=,args= | grep -F "$root" | grep -v grep || true)
    [ -z "$left" ] && break
  done
  if [ -n "$left" ]; then fail "processes still hold $root: $left"; else pass "no process left holding $root"; fi
  [ -n "${LIVE_PROOF_KEEP:-}" ] || rm -f "$root/codex/enginehome"/auth.json "$root/lifecycle/codex-home"/auth.json
}
# A real Claude Code saves choices (a first-run theme, /model, /effort) in its home's settings file, here the
# operator's: the whole file is read before anything starts, and at exit every key that differs is a named failure.
# The keys Claude Code writes itself are put back; any other key is another program's edit and stays.
settings_file="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/settings.json" settings_was=$root/settings-before.json
settings_ours='["theme", "model", "effortLevel", "modelSettings"]'
settings_now() { if [ -e "$settings_file" ]; then jq -ce 'select(type == "object")' "$settings_file"; else echo '{}'; fi; }
settings_save() { (umask 077; settings_now >"$settings_was") || { log "live-proof: $settings_file cannot be read, so nothing is started"; exit 1; }; }
settings_changed() { # the keys that differ from the saved file, one a line
  local now
  now=$(settings_now) && jq -r --slurpfile was "$settings_was" '. as $now | $was[0] as $w | ($w + $now | keys[]) as $k
    | select(($w | has($k)) != ($now | has($k)) or $w[$k] != $now[$k]) | $k' <<<"$now"
}
settings_put() { # written in place: the settings file may be a link
  local changed key back now
  [ -s "$settings_was" ] || return 0
  if ! changed=$(settings_changed); then fail "settings: $settings_file cannot be read; $settings_was holds it as it was"; return; fi
  while IFS= read -r key; do
    [ -n "$key" ] || continue
    if jq -e --arg k "$key" 'index($k) != null' <<<"$settings_ours" >/dev/null; then
      back=1; fail "settings: $key in $settings_file changed during the run; it is put back"
    else
      fail "settings: $key in $settings_file changed during the run; Claude Code does not write it by itself, so it stays"
    fi
  done <<<"$changed"
  if [ -n "${back:-}" ]; then
    if ! now=$(settings_now | jq --slurpfile was "$settings_was" --argjson ours "$settings_ours" \
      '$was[0] as $w | reduce $ours[] as $k (.; if ($w | has($k)) then .[$k] = $w[$k] else del(.[$k]) end)') ||
      ! printf '%s\n' "$now" >"$settings_file" ||
      settings_changed | jq -eR --argjson ours "$settings_ours" 'select(. as $k | $ours | index($k))' >/dev/null; then
      fail "settings: $settings_file could not be put back; $settings_was holds it as it was"; return
    fi
  fi
  rm -f "$settings_was" # it may hold keys and tokens
}
trap 'code=$?; stop_all; settings_put; log "scratch kept at $root"; [ "$failures" -eq 0 ] || code=1; exit $code' EXIT
settings_save

# input_shown ENGINE: the screen on stdin shows the chat's own input, by the marks around it; a menu, a dialog and
# a first-run screen have none of them.
input_shown() {
  sed $'s/\xc2\xa0/ /g' | case $1 in
    claude) awk '/^───/ { if (open) found = 1; rule = 1; open = 0; next } /^❯/ && rule { open = 1 } { rule = 0 } END { exit !found }' ;;
    codex) awk '/^ *$/ || /^───/ { if (open) found = 1; edge = 1; open = 0; next } /^›/ && !/^› *[0-9]+\./ && edge { open = 1 } { edge = 0 } END { exit !found }' ;;
    opencode) grep -q 'Ask anything' ;;
  esac
}
# ready ENGINE SECONDS: waits until the chat's own input is on screen twice in a row. The one dialog answered is
# Claude Code's question to trust this run's scratch folder; at any other screen nothing is typed and it fails.
ready() {
  local e=$1 deadline=$((SECONDS + $2)) screen='' seen=''
  while [ $SECONDS -lt "$deadline" ]; do
    if ! screen=$(tmux -L "${sock[$e]}" capture-pane -p -t chat 2>/dev/null); then fail "$e: its terminal is gone before its input showed; nothing was typed"; return 1; fi
    if input_shown "$e" <<<"$screen"; then
      [ -z "$seen" ] || return 0
      seen=1
    else
      seen=
      if [ "$e" = claude ] && grep -q 'Trust this folder?' <<<"$screen" && grep -qF "${ws[claude]}" <<<"$screen"; then
        if grep -q '❯ Yes, I trust' <<<"$screen"; then tmux -L "${sock[$e]}" send-keys -t chat Enter
        elif grep -q '❯ No, exit' <<<"$screen"; then tmux -L "${sock[$e]}" send-keys -t chat Down; fi
      fi
    fi
    sleep 1
  done
  fail "$e: its input was not on screen within $2 s; nothing was typed. The screen: $(grep -v '^ *$' <<<"$screen" | tail -25 | tr '\n' '|')"
  return 1
}
# onboarded: Claude Code's home has finished its first run; one that has not opens on a theme menu that a typed line answers.
onboarded() {
  if [ -z "${CLAUDE_CONFIG_DIR:-}" ]; then fail "claude: CLAUDE_CONFIG_DIR is not set, so its home may be a first run; not started"; return 1; fi
  if ! jq -e '.hasCompletedOnboarding == true' "$CLAUDE_CONFIG_DIR/.claude.json" >/dev/null 2>&1; then
    fail "claude: $CLAUDE_CONFIG_DIR/.claude.json does not say hasCompletedOnboarding: true; not started"; return 1
  fi
}

# chat_of engine: the running chat recorded for this engine's workspace.
chat_of() {
  q "select chat_id from chat where engine='$1' and directory=$(sqlq "${ws[$1]}") and state!='ended' order by updated_at desc limit 1"
}

# boot engine: first prompt, find its chat, name it lp{pid}-{engine}.
boot() {
  local e=$1 id sid
  ready "$e" 60 || return 1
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

# ---- lifecycle: chats crosschat starts itself (spec section 22) ----
claude_bin() { # the newest installed Claude Code, as the chat-experiment driver resolves it
  local vdir=$HOME/.local/share/claude/versions v
  v=$(for p in "$vdir"/*; do n=${p##*/}; [[ $n =~ ^[0-9]+(\.[0-9]+)*$ ]] && printf '%s\n' "$n"; done | sort -t. -k1,1n -k2,2n -k3,3n | tail -1)
  [ -n "$v" ] && printf '%s\n' "$vdir/$v"
}
# cx: crosschat from an environment built from an allowlist only; its workers and tmux panes inherit it.
cx() {
  env -i HOME="$HOME" PATH="$PATH" USER="${USER:-$(id -un)}" SHELL="${SHELL:-/bin/bash}" TERM="${TERM:-xterm-256color}" LANG="${LANG:-C.UTF-8}" \
    CROSSCHAT_STATE="$state" CROSSCHAT_BIN="$bin" PLUGIN_LOG_DIR="$root/logs" CROSSCHAT_TMUX_SOCKET="$root/tmux.sock" \
    CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 DISABLE_AUTOUPDATER=1 ${CLAUDE_CONFIG_DIR:+CLAUDE_CONFIG_DIR="$CLAUDE_CONFIG_DIR"} \
    "$bin" "$@" 2>>"$root/proof.log"
}
# answered NAME WORD SECONDS: the chat's last answer holds WORD; a trust dialog on its screen is accepted.
answered() {
  local deadline=$((SECONDS + $3))
  while [ $SECONDS -lt "$deadline" ]; do
    [ -n "$(q "select 1 from chat where name=$(sqlq "$1") and last_answer like $(sqlq "%$2%")")" ] && return 0
    if [ "$(q "select hosting from chat where name=$(sqlq "$1")")" = pane ] && cx capture "$1" 2>/dev/null | grep -q '❯.*Yes, I trust'; then cx keys "$1" Enter >/dev/null
    elif cx capture "$1" 2>/dev/null | grep -q 'Yes, I trust'; then cx keys "$1" Down >/dev/null; fi
    sleep 3
  done
  return 1
}
col() { q "select $2 from chat where name=$(sqlq "$1")"; }
check() { # label command...
  local label=$1; shift
  if "$@"; then pass "lifecycle: $label"; else fail "lifecycle: $label"; fi
}

lifecycle() {
  local cb ws=$root/lifecycle/ws pane=$tag-pane head=$tag-head fork=$tag-fork id sid out pid
  cb=$(claude_bin) || { fail "lifecycle: no Claude Code under ~/.local/share/claude/versions"; return; }
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  local args=(-- --plugin-dir "$repo/plugins/crosschat" --setting-sources project --permission-mode bypassPermissions --settings '{"skipDangerousModePermissionPrompt":true}')

  # A pane chat: new on tmux with a prompt after "--", hooks bind its session to the minted chat (rule 8).
  cx new --name "$pane" --directory "$ws" --terminal tmux --model "$claude_model" --bin "$cb" "Reply with the single word PANE-READY." "${args[@]}" >>"$root/proof.log" || fail "lifecycle: new on tmux refused"
  check "new on tmux answers its prompt" answered "$pane" PANE-READY 180
  id=$(col "$pane" chat_id); sid=$(col "$pane" session_id)
  check "the pane chat's session is its chat id (bound, not pending)" test "$sid" = "$id"
  out=$(cx resolve "$pane")
  check "resolve: $out" test "$(cut -f1,2,4,5 <<<"$out")" = "$id	claude	idle	pane"
  out=$(cx capture "$pane" || true)
  check "capture shows the answer" grep -q PANE-READY <<<"$out"
  cx keys --literal "$pane" "Reply with the single word KEYS-OK." >/dev/null && sleep 1 && cx keys "$pane" Enter >/dev/null
  check "keys typed a prompt that was answered" answered "$pane" KEYS-OK 120

  # Interrupt: a message row with interrupt set reaches a busy chat through its waker: Escape through its terminal (SIGINT would end the process).
  cx keys --literal "$pane" "Run the shell command: sleep 120 . Then answer with the word SLEPT." >/dev/null && sleep 1 && cx keys "$pane" Enter >/dev/null
  if poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='busy'" >/dev/null; then
    pid=$(col "$pane" host_pid)
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'Stop the sleep. Answer with the single word INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    check "an interrupt message stops the busy turn and is answered" answered "$pane" INTERRUPTED 100
    check "the interrupted host process lives on" bash -c 'ps -p "$1" >/dev/null && test "$2" = "$1"' _ "$pid" "$(col "$pane" host_pid)"
  else
    fail "lifecycle: the pane chat never showed busy"
  fi

  # reload --effort: no in-place route for Claude Code, so the pane restarts resuming the same session; --then queued.
  # --env forces the restart: with function hooks on (the operator's settings may turn them on), --effort alone retunes in place.
  cx reload --chat "$pane" --effort low --env CROSSCHAT_PROOF=reload --then "Reply with the single word RELOADED." >>"$root/proof.log" || fail "lifecycle: reload refused"
  check "reload restarted the pane and the --then message was answered" answered "$pane" RELOADED 180
  check "reload kept the session and stored the effort" test "$(col "$pane" "session_id || ' ' || effort || ' ' || state")" = "$sid low idle"
  check "the restarted process runs with --effort low" bash -c 'ps -o args= -p "$1" | grep -qF -- "--effort low"' _ "$(col "$pane" host_pid)"

  # kill, unkill, kill: the finisher stops the idle chat and closes its window.
  cx keys --literal "$pane" "Run the shell command: sleep 15 . Then answer with the word SLEPT-TWO." >/dev/null && sleep 1 && cx keys "$pane" Enter >/dev/null
  poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='busy'" >/dev/null || fail "lifecycle: the pane chat never showed busy for kill"
  cx kill "$pane" >>"$root/proof.log"
  cx unkill "$pane" >>"$root/proof.log"
  check "unkill wins over a kill pending on a busy turn" answered "$pane" SLEPT-TWO 120
  check "the unkilled chat runs on" test "$(col "$pane" "state || ' ' || kill_at")" = "idle 0"
  pid=$(col "$pane" host_pid)
  cx kill "$pane" >>"$root/proof.log"
  # /exit ends the process gracefully, so its own session-end hook may record the end before kill records killed
  poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='ended' and end_reason='killed'" >/dev/null || true
  check "kill ends the idle chat as killed" test "$(col "$pane" end_reason)" = killed
  check "the killed chat's process is gone" bash -c '! ps -p "$1" >/dev/null' _ "$pid"
  out=$(cx name "$tag-renamed" --chat "$id" || true)
  check "name of the ended chat writes the engine's own title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"

  # A headless chat: each message is one claude -p turn; the turn runner records what the hooks do not.
  cx new --name "$head" --directory "$ws" --terminal none --model "$claude_model" --bin "$cb" "Reply with the single word HEAD-OK." "${args[@]}" >>"$root/proof.log" || fail "lifecycle: new headless refused"
  check "new headless answers its prompt" answered "$head" HEAD-OK 180
  check "the headless chat is idle, not lost, between turns" test "$(col "$head" "state || ' ' || hosting || ' ' || prompt_count")" = "idle headless 1"
  cx call "$head" "Reply with the single word HEAD-TWO." >>"$root/proof.log"
  check "a message to the headless chat runs a resumed turn" answered "$head" HEAD-TWO 180
  check "the resumed turn kept the session" test "$(col "$head" session_id)" = "$(col "$head" chat_id)"

  # branch: a headless fork of the headless chat remembers its conversation.
  cx branch --chat "$head" --name "$fork" --terminal none "Which two words did you answer before? Reply with them joined by a plus sign." >>"$root/proof.log" || fail "lifecycle: branch refused"
  check "branch forks the conversation" answered "$fork" HEAD-OK+HEAD-TWO 180
  check "the fork has its own session (--fork-session --session-id) and parent" test "$(col "$fork" "session_id = chat_id and parent_chat = $(sqlq "$(col "$head" chat_id)")")" = 1

  # open the headless chat in a window: it resumes there; end stops it hard.
  pid=$(col "$head" host_pid)
  cx open "$head" >>"$root/proof.log" || fail "lifecycle: open of the headless chat refused"
  check "open moved the headless chat into a pane" test "$(col "$head" hosting)" = pane
  # Mail waiting when a session starts reaches it as context, not a turn (the start drain): call once the new process has started.
  poll 120 "select 1 from chat where name=$(sqlq "$head") and state='idle' and host_pid not in (0, ${pid:-0})" >/dev/null || fail "lifecycle: the opened chat's process never started"
  cx call "$head" "Reply with the single word OPENED-OK." >>"$root/proof.log"
  check "the opened chat answers in its pane" answered "$head" OPENED-OK 180
  cx end "$head" >>"$root/proof.log"
  check "end ends the chat as ended" test "$(col "$head" "state || ' ' || end_reason")" = "ended ended"
  cx kill "$fork" >>"$root/proof.log"
  check "kill of an idle headless chat ends it at once" test "$(col "$fork" "state || ' ' || end_reason")" = "ended killed"
}

# ---- module: the function-hook module's ops on a running pane chat (spec section 18.4) ----
module() {
  local cb ws=$root/module/ws mod=$tag-mod id pid out home
  cb=$(claude_bin) || { fail "module: no Claude Code under ~/.local/share/claude/versions"; return; }
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  local args=(-- --plugin-dir "$repo/plugins/crosschat" --setting-sources project --permission-mode bypassPermissions --settings '{"skipDangerousModePermissionPrompt":true}')
  cx new --name "$mod" --directory "$ws" --terminal tmux --model "$claude_model" --bin "$cb" --env CLAUDE_CODE_ENABLE_FUNCTION_HOOKS=1 --env CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1 "Reply with the single word MOD-READY." "${args[@]}" >>"$root/proof.log" || fail "module: new on tmux refused"
  check "module: the chat answers with function hooks on" answered "$mod" MOD-READY 180
  id=$(col "$mod" chat_id); pid=$(col "$mod" host_pid); home=$(col "$mod" home)
  cx call "$mod" "Reply with the single word PLAIN-OK." >>"$root/proof.log"
  check "module: a plain message passes the module untouched" answered "$mod" PLAIN-OK 120

  out=$(cx name "$tag-modname" --chat "$id" || true)
  check "module: name of the running chat sets the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"
  check "module: the running process took the name" bash -c 'for i in $(seq 20); do [ "$(jq -r .name "$1")" = "$2" ] && exit 0; sleep 1; done; exit 1' _ "$home/sessions/$pid.json" "$tag-modname"
  mod=$tag-modname

  out=$(cx reload --chat "$mod" --effort low 2>&1 || true)
  check "module: reload --effort retunes in place: $out" bash -c 'grep -q retuned <<<"$1"' _ "$out"
  check "module: the retuned chat kept its process" test "$(col "$mod" "host_pid || ' ' || effort")" = "$pid low"
  check "module: /effort ran in the chat's own process" bash -c 'grep -q "Set effort level to low" <<<"$1"' _ "$(cx capture "$mod" --tail 12 2>&1 || true)"
  check "module: the retune left the home's defaults as they were" bash -c '! grep -qxE "model|effortLevel|modelSettings" <<<"$1"' _ "$(settings_changed)"

  cx keys --literal "$mod" "Run the shell command: sleep 120 . Then answer with the word SLEPT." >/dev/null && sleep 1 && cx keys "$mod" Enter >/dev/null
  if poll 60 "select 1 from chat where chat_id=$(sqlq "$id") and state='busy'" >/dev/null; then
    sleep 3
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'The sleep was stopped. Answer with the single word MOD-INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    if answered "$mod" MOD-INTERRUPTED 100; then pass "lifecycle: module: an interrupt message aborts the turn and is answered"
      # Escape, the fallback, writes "[Request interrupted" into the transcript; $.turn.abort writes
      # "the turn was ended to deliver the message that follows" instead (the screen labels both "Interrupted")
      local tp; tp=$(col "$mod" transcript_path)
      check "module: the module, not Escape, ended the turn ($tp)" bash -c 'grep -q "the turn was ended to deliver" "$1" && ! grep -q "\[Request interrupted" "$1"' _ "$tp"
    else
      fail "lifecycle: module: an interrupt message aborts the turn and is answered"
      { q "select failed_reason from message where to_chat=$(sqlq "$id") and interrupt=1"; cx capture "$mod" --tail 30; } >>"$root/proof.log" 2>&1 || true
    fi
    check "module: the interrupted process lives on" test "$(col "$mod" host_pid)" = "$pid"
  else
    fail "module: the chat never showed busy"
  fi

  # the plugin's own commands reach the model with the plugin root filled in: an unfilled
  # ${CLAUDE_PLUGIN_ROOT} runs no binary, so the binary's own answer proves the path
  cx keys --literal "$mod" "/crosschat:schedule ls" >/dev/null && sleep 1 && cx keys "$mod" Enter >/dev/null
  out=; for _ in $(seq 40); do out=$(cx capture "$mod" --tail 30 2>&1 || true); grep -q "no schedules" <<<"$out" && break; sleep 1; done
  check "module: /crosschat:schedule runs the plugin's own binary" grep -q "no schedules" <<<"$out"

  cx kill "$mod" >>"$root/proof.log"
  poll 60 "select 1 from chat where chat_id=$(sqlq "$id") and state='ended' and end_reason='killed'" >/dev/null || true
  check "module: kill ends the chat as killed" test "$(col "$mod" end_reason)" = killed
  check "module: the stop op ran in the chat's own process" test "$(q "select count(*) from op where chat_id=$(sqlq "$id") and kind='stop' and done_at>0 and error=''")" = 1
  check "module: the killed chat's process is gone" bash -c '! ps -p "$1" >/dev/null' _ "$pid"
}

if [ "$mode" = module ]; then
  module
  log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
  if [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
  log "live proof FAILED: $failures check(s) ($mode)"
  exit 1
fi

# ---- messaging: call --then order, ask, watch, schedule, status --summary/--ask on a headless chat ----
# start_bare_claude PLUGIN_DIR: Claude Code in a tmux pane whose environment is kept, as a person starts it.
start_bare_claude() {
  local d=$root/claude cb
  onboarded || return 1
  cb=$(claude_bin) || { fail "join: no Claude Code under ~/.local/share/claude/versions"; return 1; }
  mkdir -p "$d/ws"
  ws[claude]=$(cd "$d/ws" && pwd -P)
  sock[claude]=lp-claude-$$
  cat >"$d/launch.sh" <<EOF
#!/bin/bash
cd ${ws[claude]} || exit 1
exec env -i HOME=$HOME PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  ${CLAUDE_CONFIG_DIR:+CLAUDE_CONFIG_DIR=$CLAUDE_CONFIG_DIR} DISABLE_AUTOUPDATER=1 CROSSCHAT_BIN=$bin CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs TMUX=\$TMUX TMUX_PANE=\$TMUX_PANE \\
  $cb --model $claude_model --permission-mode bypassPermissions --setting-sources project --plugin-dir $1 --settings '{"skipDangerousModePermissionPrompt":true,"cleanupPeriodDays":36500}'
EOF
  chmod +x "$d/launch.sh"
  tmux -L "${sock[claude]}" new-session -d -s chat -x 200 -y 50 "$d/launch.sh"
  started+=(claude)
}

# join: chats that were open before crosschat was installed. Each engine starts without it and answers once; then
# crosschat is put in place. Claude Code loads it by itself when mail waits, Codex when `join` restarts it.
join_mode() {
  local plug=$root/join/plugin home=$root/codex/enginehome engines=(claude codex) e id sid out pid
  mkdir -p "$plug/.claude-plugin"
  echo '{"name":"crosschat","version":"0.0.1","description":"before the install"}' >"$plug/.claude-plugin/plugin.json"
  start_bare_claude "$plug" || engines=(codex)
  mkdir -p "$root/codex/ws" "$home"
  codex_home_setup "$home" "$(cd "$root/codex/ws" && pwd -P)"
  cp "$home/config.toml" "$root/join/config.toml"; mv "$home/hooks.json" "$root/join/hooks.json"
  sed '/^\[mcp_servers/,$d' "$root/join/config.toml" >"$home/config.toml"
  start_codex
  for e in "${engines[@]}"; do
    ready "$e" 60 || continue
    type_in "$e" "Reply with the single word EARLY."
    for _ in $(seq 1 40); do
      cx ls --all >/dev/null || true
      id=$(q "select chat_id from chat where engine='$e' and directory=$(sqlq "${ws[$e]}") and last_answer like '%EARLY%'")
      [ -n "$id" ] && break
      sleep 3
    done
    check "join: $e: a chat with no crosschat in it is found with its answer" test -n "$id"
    [ -n "$id" ] || continue
    sid=$(q "select session_id from chat where chat_id='$id'"); pid=$(q "select host_pid from chat where chat_id='$id'")
    cx name "$tag-j$e" --chat "$id" >>"$root/proof.log" || fail "join: $e: naming refused"
    check "join: $e: its recorded process runs in the chat's folder" test "$(readlink "/proc/$pid/cwd" 2>/dev/null || lsof -a -p "$pid" -d cwd -Fn | sed -n 's/^n//p')" = "${ws[$e]}"
    if [ "$e" = claude ]; then
      cp -R "$repo/plugins/crosschat/." "$plug/"
      cx call "$tag-j$e" "Reply with the single word JOINED-$e." >>"$root/proof.log" || fail "join: $e: call refused"
    else
      cp "$root/join/config.toml" "$home/config.toml"; cp "$root/join/hooks.json" "$home/hooks.json"
      cx call "$tag-j$e" "Reply with the single word JOINED-$e." >>"$root/proof.log" || fail "join: $e: call refused"
      out=$(cx join "$tag-j$e" || true)
      check "join: $e: $out" grep -q 'restarts in place' <<<"$out"
    fi
    check "join: $e: the waiting message is answered" answered "$tag-j$e" "JOINED-$e" 240
    check "join: $e: it is the same chat on the same session" test "$(col "$tag-j$e" "chat_id || ' ' || session_id")" = "$id $sid"
    out=$(cx join "$tag-j$e" || true)
    check "join: $e: then $out" grep -q 'reaches it already' <<<"$out"
    case $e in claude) out=/context ;; codex) out=/status ;; esac
    cx call "$tag-j$e" "$out" >>"$root/proof.log" || fail "join: $e: call $out refused"
    check "join: $e: $out is typed into its own input" delivered "$out" 90
    if [ "$e" = claude ]; then check "join: claude: its process never restarted" test "$(col "$tag-j$e" host_pid)" = "$pid"; fi
  done
}

messaging() {
  local cb ws=$root/messaging/ws m=$tag-msg out code
  cb=$(claude_bin) || { fail "messaging: no Claude Code under ~/.local/share/claude/versions"; return; }
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  local args=(-- --plugin-dir "$repo/plugins/crosschat" --setting-sources project --permission-mode bypassPermissions --settings '{"skipDangerousModePermissionPrompt":true}')
  cx new --name "$m" --directory "$ws" --terminal none --model "$claude_model" --bin "$cb" "Reply with the single word MSG-READY." "${args[@]}" >>"$root/proof.log" || fail "messaging: new refused"
  answered "$m" MSG-READY 180 || { fail "messaging: the chat never answered its prompt"; return; }
  out=$(cx ask "$m" "Reply with the single word ASK-ONE." --timeout 150 || true)
  check "messaging: ask returns the answer to its own message" test "$out" = ASK-ONE
  cx ask "$m" "Reply with the single word ASK-TWO." --timeout 150 --json >"$root/messaging/ask.json" || true
  check "messaging: ask --json names the outcome" test "$(jq -r '.outcome // .data.outcome // empty' "$root/messaging/ask.json" 2>/dev/null)" = answered
  cx ask "$tag-no-such-chat" "hello" >/dev/null 2>&1 && code=0 || code=$?
  check "messaging: ask of an unknown chat exits 4" test "$code" = 4
  cx call "$m" "Reply with the single word THEN-A." --then "Reply with the single word THEN-B." >>"$root/proof.log" || fail "messaging: call --then refused"
  check "messaging: the --then row is delivered after its predecessor answered" answered "$m" THEN-B 240
  check "messaging: the --then rows were delivered in order" test "$(q "select group_concat(delivered_at>0)||':'||(max(case when after_id>0 then delivered_at end) >= max(case when after_id=0 then delivered_at end)) from (select delivered_at, after_id from message where to_chat=(select chat_id from chat where name=$(sqlq "$m")) and body like '%THEN-%' order by message_id)")" = "1,1:1"
  out=$(cx status "$m" --summary 2>>"$root/proof.log" || true)
  check "messaging: status --summary prints a summary" test -n "$out"
  # --ask reads the chat's screen; a headless chat has none, the no-terminal exit
  cx status "$m" --ask >/dev/null 2>>"$root/proof.log" && code=0 || code=$?
  check "messaging: status --ask of a headless chat exits 9 (no terminal)" test "$code" = 9
  out=$(cx schedule set --in 5s --prompt "Reply with the single word SCHED-OK." --chat "$m" 2>>"$root/proof.log" || true)
  check "messaging: schedule set --in is armed" test -n "$out"
  check "messaging: a one-shot schedule fires and its message is answered" answered "$m" SCHED-OK 240
  out=$(cx schedule ls 2>>"$root/proof.log" || true)
  check "messaging: the fired one-shot schedule is gone" bash -c '! grep -q "SCHED-OK" <<<"$1"' _ "$out"
  cx watch "$m" --once --poll 1 >"$root/messaging/watch.out" 2>>"$root/proof.log" &
  local wp=$!
  cx call "$m" "Reply with the single word WATCH-OK." >>"$root/proof.log" || true
  local i=0; while kill -0 "$wp" 2>/dev/null && [ $i -lt 90 ]; do sleep 2; i=$((i + 1)); done
  kill "$wp" 2>/dev/null || true
  check "messaging: watch --once prints an IDLE line for the chat" bash -c 'grep -q "^IDLE " "$1"' _ "$root/messaging/watch.out"
  cx kill "$m" >>"$root/proof.log" 2>&1 || true
}

# ---- lifecycle on Codex: the same verbs, Codex's command lines (spec section 18.2) ----
lifecycle_codex() {
  local ws=$root/lifecycle/codex-ws home=$root/lifecycle/codex-home pane=$tag-cpane head=$tag-chead fork=$tag-cfork wait=$tag-cwait id sid out pid idx
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  codex_home_setup "$home" "$ws"
  idx=$home/session_index.jsonl
  local args=(-- --dangerously-bypass-hook-trust --disable memories)

  # A pane chat: new on tmux; its thread id is unknown until the first hook binds it to the minted chat (rule 8).
  cx new --engine codex --name "$pane" --directory "$ws" --home "$home" --terminal tmux --model "$codex_model" --bin "$codex_bin" "Reply with the single word PANE-READY." "${args[@]}" >>"$root/proof.log" || fail "lifecycle codex: new on tmux refused"
  check "codex: new on tmux answers its prompt" answered "$pane" PANE-READY 180
  id=$(col "$pane" chat_id); sid=$(col "$pane" session_id)
  check "codex: the first hook bound the thread to the minted chat (session $sid is no pending id and no chat id)" bash -c '[[ $1 != pending:* && $1 != "$2" && $1 =~ ^[0-9a-f-]{36}$ ]]' _ "$sid" "$id"
  out=$(cx resolve "$pane")
  check "codex: resolve: $out" test "$(cut -f1,2,4,5 <<<"$out")" = "$id	codex	idle	pane"
  check "codex: the pane's terminal is recorded" test "$(col "$pane" terminal)" != ""
  out=$(cx capture "$pane" || true)
  check "codex: capture shows the answer" grep -q PANE-READY <<<"$out"
  cx keys --literal "$pane" "Reply with the single word KEYS-OK." >/dev/null && sleep 1 && cx keys "$pane" Enter >/dev/null
  check "codex: keys typed a prompt that was answered" answered "$pane" KEYS-OK 120

  # name: one whole line appended to the session index under its lock, by thread UUID.
  out=$(cx name "$pane-n" --chat "$id" || true)
  check "codex: name of a running chat writes the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"
  check "codex: the session index's last line for the thread holds the name" bash -c 'jq -rs --arg s "$2" "[.[] | select(.id == \$s)] | last | .thread_name" "$1" | grep -qx -- "$3"' _ "$idx" "$sid" "$pane-n"
  check "codex: every session index line is whole JSON" bash -c 'jq -e . "$1" >/dev/null' _ "$idx"
  cx name "$pane" --chat "$id" >>"$root/proof.log" || fail "lifecycle codex: renaming back refused"

  # Interrupt: no native route, so the waker sends Escape through the pane (SIGINT would end the process).
  cx keys --literal "$pane" "Run the shell command: sleep 120 . Then answer with the word SLEPT." >/dev/null && sleep 1 && cx keys "$pane" Enter >/dev/null
  if poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='busy'" >/dev/null; then
    pid=$(col "$pane" host_pid)
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'Stop the sleep. Answer with the single word INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    check "codex: an interrupt message stops the busy turn and is answered" answered "$pane" INTERRUPTED 120
    check "codex: the interrupted host process lives on" bash -c 'ps -p "$1" >/dev/null && test "$2" = "$1"' _ "$pid" "$(col "$pane" host_pid)"
  else
    fail "lifecycle codex: the pane chat never showed busy"
  fi

  # reload --effort: no in-place route, so the pane restarts resuming the same thread; --then queued.
  cx reload --chat "$pane" --effort high --then "Reply with the single word RELOADED." >>"$root/proof.log" || fail "lifecycle codex: reload refused"
  check "codex: reload restarted the pane and the --then message was answered" answered "$pane" RELOADED 180
  check "codex: reload kept the thread and stored the effort" test "$(col "$pane" "session_id || ' ' || effort || ' ' || state")" = "$sid high idle"
  check "codex: the restarted process runs resume with the effort" bash -c 'a=$(ps -o args= -p "$1"); grep -qF -- "resume $2" <<<"$a" && grep -qF -- "model_reasoning_effort=high" <<<"$a"' _ "$(col "$pane" host_pid)" "$sid"

  # An interactive fork: codex fork {thread}, bound to its own chat by the first hook.
  cx branch --chat "$pane" --name "$fork" --terminal tmux "Which single word did you answer to my very first request? Reply with it and nothing else." >>"$root/proof.log" || fail "lifecycle codex: branch refused"
  check "codex: branch in a pane forks the conversation" answered "$fork" PANE-READY 180
  check "codex: the fork has its own thread and its parent" test "$(col "$fork" "session_id != '$sid' and session_id not like 'pending:%' and parent_chat = $(sqlq "$id")")" = 1
  cx kill "$fork" >>"$root/proof.log" || true

  # waiting: a permission request in a read-only sandbox.
  cx new --engine codex --name "$wait" --directory "$ws" --home "$home" --terminal tmux --model "$codex_model" --bin "$codex_bin" "Run the shell command: touch $root/lifecycle/outside-$$ . It may need your approval. Then answer with the word TOUCHED." -- --dangerously-bypass-hook-trust --disable memories -a on-request -s read-only >>"$root/proof.log" || fail "lifecycle codex: new for the permission check refused"
  check "codex: a permission request records waiting for permission" poll 180 "select 1 from chat where name=$(sqlq "$wait") and state='waiting' and waiting_for='permission'"
  cx keys "$wait" Enter >/dev/null
  check "codex: approving ends the wait and the turn is answered" answered "$wait" TOUCHED 120
  check "codex: the answered chat is idle with no wait recorded" test "$(col "$wait" "state || ' ' || waiting_for")" = "idle "
  cx kill "$wait" >>"$root/proof.log" || true

  # kill: SIGTERM to the host; the chat ends as killed.
  pid=$(col "$pane" host_pid)
  cx kill "$pane" >>"$root/proof.log"
  poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='ended'" >/dev/null || true
  check "codex: kill ends the chat as killed" test "$(col "$pane" end_reason)" = killed
  check "codex: the killed chat's process is gone" bash -c '! ps -p "$1" >/dev/null' _ "$pid"
  out=$(cx name "$tag-crenamed" --chat "$id" || true)
  check "codex: name of the ended chat writes the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"

  # A headless chat: each message is one codex exec turn; the thread id comes from thread.started.
  cx new --engine codex --name "$head" --directory "$ws" --home "$home" --terminal none --model "$codex_model" --bin "$codex_bin" "Reply with the single word HEAD-OK." "${args[@]}" >>"$root/proof.log" || fail "lifecycle codex: new headless refused"
  check "codex: new headless answers its prompt" answered "$head" HEAD-OK 180
  check "codex: the headless chat is idle between turns, its session a thread id" test "$(col "$head" "state || ' ' || hosting || ' ' || prompt_count || ' ' || (session_id not like 'pending:%' and session_id != chat_id)")" = "idle headless 1 1"
  sid=$(col "$head" session_id)
  cx call "$head" "Reply with the single word HEAD-TWO." >>"$root/proof.log"
  check "codex: a message to the headless chat runs a resumed turn" answered "$head" HEAD-TWO 180
  check "codex: the resumed turn kept the thread" test "$(col "$head" session_id)" = "$sid"

  # branch: a headless fork of the headless chat remembers its conversation.
  cx branch --chat "$head" --name "$tag-cheadfork" --terminal none "Which two words did you answer before? Reply with them joined by a plus sign." >>"$root/proof.log" || fail "lifecycle codex: headless branch refused"
  check "codex: a headless branch forks the conversation" answered "$tag-cheadfork" HEAD-OK+HEAD-TWO 180
  check "codex: the headless fork has its own thread and its parent" test "$(col "$tag-cheadfork" "session_id != '$sid' and parent_chat = $(sqlq "$(col "$head" chat_id)")")" = 1

  # open the headless chat in a window: codex resume {thread}; end stops it.
  pid=$(col "$head" host_pid)
  cx open "$head" >>"$root/proof.log" || fail "lifecycle codex: open of the headless chat refused"
  check "codex: open moved the headless chat into a pane" test "$(col "$head" hosting)" = pane
  poll 120 "select 1 from chat where name=$(sqlq "$head") and state='idle' and host_pid not in (0, ${pid:-0})" >/dev/null || fail "lifecycle codex: the opened chat's process never started"
  cx call "$head" "Reply with the single word OPENED-OK." >>"$root/proof.log"
  check "codex: the opened chat answers in its pane" answered "$head" OPENED-OK 180
  cx end "$head" >>"$root/proof.log"
  check "codex: end ends the chat as ended" test "$(col "$head" "state || ' ' || end_reason")" = "ended ended"
  cx kill "$tag-cheadfork" >>"$root/proof.log"
  check "codex: kill of an idle headless chat ends it at once" test "$(col "$tag-cheadfork" "state || ' ' || end_reason")" = "ended killed"
}

# ---- lifecycle on OpenCode: the plugin's do lines and waiting lines, the headless run (spec section 18.3) ----
lifecycle_opencode() {
  local ws=$root/lifecycle/opencode-ws pane=$tag-opane head=$tag-ohead fork=$tag-ofork id sid out pid cfg
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  [ -d "$ws/.git" ] || git -C "$ws" init -q
  # bash asks except sleep, so a permission prompt can be waited on and a long turn runs unasked.
  cfg='{"plugin":["file://'$repo'/plugins/crosschat/opencode.js"],"permission":{"bash":{"*":"ask","sleep *":"allow"}}}'
  local args=(--env "OPENCODE_CONFIG_CONTENT=$cfg" --model "$opencode_model" --bin "$opencode_bin")

  # A pane chat: new on tmux with a prompt, the plugin binds its session to the minted chat (rule 8).
  cx new --engine opencode --name "$pane" --directory "$ws" --terminal tmux "${args[@]}" "Reply with the single word PANE-READY." >>"$root/proof.log" || fail "lifecycle opencode: new on tmux refused"
  check "opencode: new on tmux answers its prompt" answered "$pane" PANE-READY 180
  id=$(col "$pane" chat_id); sid=$(col "$pane" session_id)
  check "opencode: the pane chat is bound to a real session" test "$(col "$pane" "session_id not like 'pending:%' and hosting = 'pane'")" = 1

  # name: op rename sets the session's own title through the plugin.
  out=$(cx name "$tag-orenamed" --chat "$id" || true)
  check "opencode: name sets the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"

  # waiting: a permission prompt is a waiting chat until it is answered.
  cx keys --literal "$tag-orenamed" "Run the shell command: echo WAIT-OK" >/dev/null && sleep 1 && cx keys "$tag-orenamed" Enter >/dev/null
  check "opencode: a permission prompt makes the chat waiting for permission" poll 90 "select 1 from chat where chat_id=$(sqlq "$id") and state='waiting' and waiting_for='permission'"
  cx keys "$tag-orenamed" Enter >/dev/null
  check "opencode: answering the permission ends the wait and the turn answers" answered "$tag-orenamed" WAIT-OK 120

  # Interrupt: the plugin aborts the session and acks once it is idle; the mail follows.
  cx keys --literal "$tag-orenamed" "Run the shell command: sleep 120 . Then answer with the word SLEPT." >/dev/null && sleep 1 && cx keys "$tag-orenamed" Enter >/dev/null
  if poll 60 "select 1 from chat where chat_id=$(sqlq "$id") and state='busy'" >/dev/null; then
    pid=$(col "$tag-orenamed" host_pid)
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'Stop the sleep. Answer with the single word INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    check "opencode: an interrupt message stops the busy turn and is answered" answered "$tag-orenamed" INTERRUPTED 120
    check "opencode: the interrupted host process lives on" bash -c 'ps -p "$1" >/dev/null' _ "$pid"
  else
    fail "lifecycle opencode: the pane chat never showed busy"
  fi

  # kill: the only chat of its process is stopped through the TUI's own exit.
  pid=$(col "$tag-orenamed" host_pid)
  cx kill "$tag-orenamed" >>"$root/proof.log"
  poll 90 "select 1 from chat where chat_id=$(sqlq "$id") and state='ended'" >/dev/null || true
  check "opencode: kill ends the chat as killed" test "$(col "$tag-orenamed" end_reason)" = killed
  check "opencode: the killed chat's process is gone" bash -c '! ps -p "$1" >/dev/null' _ "$pid"

  # A headless chat: each message is one opencode run turn; the session id comes from its JSON.
  cx new --engine opencode --name "$head" --directory "$ws" --terminal none "${args[@]}" "Reply with the single word HEAD-OK." >>"$root/proof.log" || fail "lifecycle opencode: new headless refused"
  check "opencode: new headless answers its prompt" answered "$head" HEAD-OK 180
  check "opencode: the headless chat is idle between turns, its session real" test "$(col "$head" "state || ' ' || hosting || ' ' || prompt_count || ' ' || (session_id not like 'pending:%')")" = "idle headless 1 1"
  sid=$(col "$head" session_id)
  cx call "$head" "Reply with the single word HEAD-TWO." >>"$root/proof.log"
  check "opencode: a message to the headless chat runs a resumed turn" answered "$head" HEAD-TWO 180
  check "opencode: the resumed turn kept the session" test "$(col "$head" session_id)" = "$sid"

  cx branch --chat "$head" --name "$fork" --terminal none "Which two words did you answer before? Reply with them joined by a plus sign." >>"$root/proof.log" || fail "lifecycle opencode: branch refused"
  check "opencode: a headless branch forks the conversation" answered "$fork" HEAD-OK+HEAD-TWO 180
  check "opencode: the fork has its own session and its parent" test "$(col "$fork" "session_id != '$sid' and parent_chat = $(sqlq "$(col "$head" chat_id)")")" = 1

  # open the headless chat in a window: opencode -s {session}; end stops it.
  pid=$(col "$head" host_pid)
  cx open "$head" >>"$root/proof.log" || fail "lifecycle opencode: open of the headless chat refused"
  check "opencode: open moved the headless chat into a pane" test "$(col "$head" hosting)" = pane
  poll 120 "select 1 from chat where name=$(sqlq "$head") and state='idle' and host_pid not in (0, ${pid:-0})" >/dev/null || fail "lifecycle opencode: the opened chat's process never started"
  cx call "$head" "Reply with the single word OPENED-OK." >>"$root/proof.log"
  check "opencode: the opened chat answers in its pane" answered "$head" OPENED-OK 180
  cx end "$head" >>"$root/proof.log"
  check "opencode: end ends the chat as ended" test "$(col "$head" "state || ' ' || end_reason")" = "ended ended"
  cx kill "$fork" >>"$root/proof.log"
  check "opencode: kill of an idle headless chat ends it at once" test "$(col "$fork" "state || ' ' || end_reason")" = "ended killed"
}

if [ "$mode" = messaging ] || [ "$mode" = join ]; then
  case $mode in join) join_mode ;; *) messaging ;; esac
  if [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
  log "live proof FAILED: $failures check(s) ($mode)"
  exit 1
fi

if [ "$mode" = lifecycle-opencode ]; then
  lifecycle_opencode
  if [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
  log "live proof FAILED: $failures check(s) ($mode)"
  exit 1
fi

if [ "$mode" = lifecycle ] || [ "$mode" = lifecycle-codex ]; then
  [ "$mode" = lifecycle-codex ] || lifecycle
  lifecycle_codex
  log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
  if [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
  log "live proof FAILED: $failures check(s) ($mode)"
  exit 1
fi

engines=(claude codex opencode)
[ "$mode" = full ] && mode=matrix && full=1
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

[ -z "${full:-}" ] || { lifecycle; lifecycle_opencode; messaging; module; join_mode; }
log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
if [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
log "live proof FAILED: $failures check(s) ($mode)"
exit 1
