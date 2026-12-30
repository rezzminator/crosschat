#!/usr/bin/env bash
# Live proof: real Claude Code, Codex, OpenCode and omp sessions, each under its own private tmux server, sharing one
# scratch crosschat state; asserts on the registry database itself.
# Usage: scripts/live-proof.sh {claude|codex|opencode|omp|matrix|lifecycle|lifecycle-codex|lifecycle-herdr|lifecycle-opencode|lifecycle-omp|messaging|module|join|delivery|delivery-claude|delivery-codex|delivery-opencode|delivery-omp|full}
#   one engine: start it, send it a message from the shell, wait for its answer.
#   matrix: every engine, omp only when OMP_MODEL and OMP_KEY_VAR are set; every ordered engine pair sends a ping that the receiver answers back through crosschat;
#   one busy receiver per engine; one ended Codex receiver gets its mail queued and delivered on resume.
#   lifecycle: Claude Code chats crosschat itself starts, shows, drives, reloads, forks and stops, in a tmux server
#   of its own and headless, then the same on Codex (lifecycle-codex runs only that; lifecycle-opencode runs only the OpenCode one: a pane chat with the plugin, named,
#   asked for a permission, interrupted, killed, then a headless chat, its branch and its open in a window). module: a Claude Code pane chat with function hooks on, renamed, retuned, interrupted
#   and stopped by the plugin's hooks module. messaging: call --then, ask, watch, schedule and status --summary/--ask on a headless Claude Code chat. full: matrix, then lifecycle, then messaging, then module, then join.
#   join: a Claude Code and a Codex chat started before crosschat is installed in their homes, found, messaged and joined.
#   delivery: per engine, 10 messages to a fresh, an idle, a busy and an interrupted chat, each counted in the engine's own
#   transcript (exactly once), and no key typed into any pane meanwhile. delivery-{engine} runs one engine.
#   lifecycle-omp: the omp chats crosschat itself starts: a pane chat named, asked for an approval, interrupted, killed,
#   then a headless one, its branch and its open in a window, and a start that would change omp's context, refused.
#   omp's input looks as its settings say, so this script types no prompt into it: a prompt comes as a message.
#   lifecycle-herdr: the lifecycle proof (Claude Code, then Codex) in Herdr panes, on a Herdr server of its own.
# Env: LIVE_PROOF_DIR (default /tmp/crosschat/live-proof/{run}), CODEX_BIN, OPENCODE_BIN, OMP_BIN (default: the
#   command on PATH), CODEX_MODEL, OPENCODE_MODEL, CLAUDE_MODEL, OMP_MODEL (provider/model, no default), OMP_KEY_VAR (the
#   name of the variable of this environment that holds the provider's API key, such as OPENCODE_API_KEY), LIVE_PROOF_KEEP=1 keeps the scratch homes.
# Every engine runs with HOME and its config home inside the run's scratch folder, so none of the operator's settings,
# sessions or config is opened by it. Read of the operator's, read-only: Claude Code's login (its access token alone,
# through scripts/claude-signin.sh), Codex's auth.json (copied without its refresh token), and settings.json's sha256
# before and after. Text is typed only into a chat's own input.
# Exit 0 when every check passed; 1 names each failed check; on every exit path each session is stopped and the
# scratch homes are removed.
set -euo pipefail
[ "${BASH_VERSINFO[0]}" -ge 4 ] || { echo "live-proof: needs bash 4 or later (associative arrays)" >&2; exit 1; }

repo=$(cd "$(dirname "$0")/.." && pwd)
mode=${1:-matrix}
case $mode in claude|codex|opencode|omp|matrix|lifecycle|lifecycle-codex|lifecycle-herdr|lifecycle-opencode|lifecycle-omp|messaging|module|join|delivery|delivery-claude|delivery-codex|delivery-opencode|delivery-omp|full) ;; *) sed -n '4,19p' "$0" >&2; exit 2 ;; esac

run=$(date -u +%Y%m%dT%H%M%SZ)-$$
root=${LIVE_PROOF_DIR:-/tmp/crosschat/live-proof/$run}
codex_bin=${CODEX_BIN:-$(command -v codex || echo /opt/homebrew/bin/codex)}
opencode_bin=${OPENCODE_BIN:-$(command -v opencode || echo "$HOME/.opencode/bin/opencode")}
omp_bin=${OMP_BIN:-$(command -v omp || echo "$HOME/.local/bin/omp")}
claude_model=${CLAUDE_MODEL:-haiku}
# omp signs in with an API key alone: its own login is never read. The key is taken here, before the scrub below.
omp_model=${OMP_MODEL:-} omp_key_var=${OMP_KEY_VAR:-} omp_key=
if [ -n "$omp_key_var" ]; then
  [[ $omp_key_var =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || { echo "live-proof: OMP_KEY_VAR is no variable name" >&2; exit 1; }
  omp_key=${!omp_key_var:-}
fi
omp_on=
[ -z "$omp_model" ] || [ -z "$omp_key" ] || omp_on=1
case $mode in omp|lifecycle-omp|delivery-omp) [ -n "$omp_on" ] || { echo "live-proof: omp needs OMP_MODEL, and OMP_KEY_VAR naming a variable that holds the provider's API key; nothing is started" >&2; exit 1; } ;; esac
# The operator's homes, read only as the header says; the newest installed Claude Code is found while HOME is still theirs.
real_home=$HOME real_claude=${CLAUDE_CONFIG_DIR:-$HOME/.claude} real_codex=${CODEX_HOME:-$HOME/.codex}
claude_real=$(vdir=$HOME/.local/share/claude/versions; for p in "$vdir"/*; do n=${p##*/}; [[ ! $n =~ ^[0-9]+(\.[0-9]+)*$ ]] || printf '%s\n' "$n"; done | sort -t. -k1,1n -k2,2n -k3,3n | tail -1)
claude_real=${claude_real:+$real_home/.local/share/claude/versions/$claude_real}
need_claude=
case $mode in claude|matrix|full|lifecycle|lifecycle-herdr|messaging|module|join|delivery|delivery-claude) need_claude=1 ;; esac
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

for tool in tmux sqlite3 jq git go ps; do command -v "$tool" >/dev/null || { echo "live-proof: $tool is not on PATH" >&2; exit 1; }; done

log "building the binary into $root/bin"
go -C "$repo" build -o "$root/bin/crosschat" ./cmd/crosschat
bin=$root/bin/crosschat
export CROSSCHAT_STATE=$state CROSSCHAT_BIN=$bin PLUGIN_LOG_DIR=$root/logs
# Nothing here may reach the terminal or the Herdr server the script was run from: crosschat's "auto" terminal takes
# a running Herdr, so Herdr's socket is one of this run's own, served only in lifecycle-herdr.
herdr_sock=$root/herdr/h.sock
herdr_pid=
unset HERDR_ENV HERDR_PANE_ID HERDR_TAB_ID HERDR_WORKSPACE_ID HERDR_SESSION TMUX TMUX_PANE
export HERDR_SOCKET_PATH=$herdr_sock
term=tmux
[ "$mode" != lifecycle-herdr ] || term=herdr

# ---- the scratch homes: from here on HOME and every engine's config home lie under $root ----
for v in $(compgen -e); do case $v in XDG_*|CLAUDE*|ANTHROPIC_*|CODEX_HOME|CODEX_THREAD_ID|OPENCODE_CONFIG*|CROSSCHAT_SESSION|OMPCODE|OMP_*|PI_*) unset "$v" ;; esac; done
scratch_home=$root/home claude_home=$root/claude-home
(umask 077; mkdir -p "$scratch_home" "$claude_home")
export HOME=$scratch_home CLAUDE_CONFIG_DIR=$claude_home PATH="$root/bin:$PATH"
signin=("$repo/scripts/claude-signin.sh" "$real_home" "$real_claude")
claude_bin=$root/bin/claude
if [ -n "$need_claude" ]; then
  [ -x "$claude_real" ] || { echo "live-proof: no Claude Code under $real_home/.local/share/claude/versions" >&2; exit 1; }
  left=$("${signin[@]}" left) || { echo "live-proof: the Claude login in $real_claude cannot be read; nothing is started" >&2; exit 1; }
  [ "$left" -ge 35 ] || { echo "live-proof: the Claude login has $left min left, need 35; nothing is started" >&2; exit 1; }
  log "claude: $("$claude_real" --version), the login's access token has $left min left"
  # "claude" for every chat crosschat starts, reloads or wakes: the real binary, signed in on fd 3.
  { echo '#!/usr/bin/env bash'; printf 'exec'; printf ' %q' "${signin[@]}" "$claude_real"; echo ' "$@"'; } >"$claude_bin"
  chmod 700 "$claude_bin"
  # A home past its first run that trusts the run's own folders, and no other.
  jq -n --arg r "$root" '{hasCompletedOnboarding: true, theme: "dark", projects: (["claude/ws", "lifecycle/ws", "module/ws", "messaging/ws", "delivery/claude-ws"]
    | map({("\($r)/\(.)"): {hasTrustDialogAccepted: true, hasCompletedProjectOnboarding: true}}) | add)}' >"$claude_home/.claude.json"
  echo '{"theme":"dark","skipDangerousModePermissionPrompt":true,"cleanupPeriodDays":36500}' >"$claude_home/settings.json"
fi
# The operator's settings file is read once before and once after, for a note: the owner edits it, nothing here does.
settings_hash() {
  [ -e "$real_claude/settings.json" ] || { echo absent; return; }
  { if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi; } <"$real_claude/settings.json" | cut -c1-64
}
settings_before=$(settings_hash)
log "the operator's settings.json sha256 before: $settings_before"
# clean: the environment built from an allowlist only that crosschat, its terminals and their chats run in.
clean=(env -i HOME="$HOME" PATH="$PATH" USER="${USER:-$(id -un)}" SHELL="${SHELL:-/bin/bash}" TERM="${TERM:-xterm-256color}" LANG="${LANG:-C.UTF-8}"
  CROSSCHAT_STATE="$state" CROSSCHAT_BIN="$bin" PLUGIN_LOG_DIR="$root/logs" CROSSCHAT_TMUX_SOCKET="$root/tmux.sock" HERDR_SOCKET_PATH="$herdr_sock"
  CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 DISABLE_AUTOUPDATER=1 CLAUDE_CONFIG_DIR="$claude_home")

# run_processes: "pid pgid argv environment" of every process of this run, known by the scratch HOME it was given.
run_processes() { ps axeww -o pid=,pgid=,args= | grep -F "HOME=$scratch_home" | grep -v 'grep -F' || true; }
# token_unseen: no argv and no environment of a process of this run holds the Claude access token.
token_unseen() {
  [ -n "$need_claude" ] || return 0
  local seen
  seen=$(run_processes)
  [ -n "$seen" ] || { fail "sign-in: no process of this run to look at"; return; }
  "${signin[@]}" token >/dev/null || { fail "sign-in: the access token cannot be read, so nothing is proven"; return; }
  if grep -qF -f <("${signin[@]}" token) <<<"$seen"; then fail "sign-in: the access token is in the argv or environment of a process"
  else pass "sign-in: the access token is in no argv or environment of $(wc -l <<<"$seen" | tr -d ' ') processes of the run"; fi
}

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
  ready "$1" 60 || return 1
  [ "$1" != omp ] || { omp_told "$(chat_of omp)" "$2"; return; }
  if tmux -L "${sock[$1]}" send-keys -t chat -l "$2" && sleep 1 && tmux -L "${sock[$1]}" send-keys -t chat Enter; then
    # A loaded host's screen can take the Enter for part of a paste: the last prompt line then still holds the text.
    for _ in 1 2 3; do
      sleep 3
      tmux -L "${sock[$1]}" capture-pane -p -t chat 2>/dev/null | grep -E '^[›❯]' | tail -n 1 | grep -qF -- "${2:0:30}" || break
      tmux -L "${sock[$1]}" send-keys -t chat Enter
    done
    return 0
  fi
  fail "$1: tmux could not type into its pane"
  return 1
}

start_claude() { start_bare_claude "$repo/plugins/crosschat"; }

# start_bare_claude PLUGIN_DIR: Claude Code in a tmux pane of its own, as a person starts it.
start_bare_claude() {
  local d=$root/claude
  mkdir -p "$d/ws"
  [ -d "$d/ws/.git" ] || git -C "$d/ws" init -q
  ws[claude]=$(cd "$d/ws" && pwd -P)
  sock[claude]=lp-claude-$$
  cat >"$d/launch.sh" <<EOF
#!/bin/bash
cd ${ws[claude]} || exit 1
exec env -i HOME=$HOME PATH=$root/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  CLAUDE_CONFIG_DIR=$claude_home CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 DISABLE_AUTOUPDATER=1 CROSSCHAT_BIN=$bin CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs TMUX=\$TMUX TMUX_PANE=\$TMUX_PANE \\
  $claude_bin --model $claude_model --permission-mode bypassPermissions --setting-sources project --plugin-dir $1 --settings '{"skipDangerousModePermissionPrompt":true}'
EOF
  chmod +x "$d/launch.sh"
  tmux -L "${sock[claude]}" new-session -d -s chat -x 200 -y 50 "$d/launch.sh"
  started+=(claude)
}

# codex_home_setup HOME WORKSPACE: a scratch CODEX_HOME holding a copy of the operator's login without its refresh
# token, so Codex cannot rotate it away (mode 0600, removed with the run),
# the crosschat MCP door and the five hooks, WORKSPACE trusted.
codex_home_setup() {
  local home=$1 wsdir=$2
  [ ! -f "$home/config.toml" ] || return 0
  mkdir -p "$home"
  (umask 077; jq 'if .tokens then .tokens.refresh_token = "" else . end' "$real_codex/auth.json" >"$home/auth.json")
  jq -e '(.tokens.refresh_token // "") == ""' "$home/auth.json" >/dev/null || { fail "codex: the scratch auth.json still holds a refresh token"; exit 1; }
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
exec env -i HOME=$HOME PATH=$(dirname "$codex_bin"):/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  CODEX_HOME=$home CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs TMUX=\$TMUX TMUX_PANE=\$TMUX_PANE \\
  $codex_bin --disable memories --dangerously-bypass-hook-trust ${*}
EOF
  chmod +x "$d/launch.sh"
  tmux -L "${sock[codex]}" new-session -d -s chat -x 200 -y 50 "$d/launch.sh"
  started+=(codex)
}

# opencode_warm: the scratch home's first start with a plugin installs OpenCode's plugin packages and model list,
# minutes during which its screen stays blank: done once, before the first chat, with no model call.
opencode_warm() {
  [ ! -d "$scratch_home/.config/opencode/node_modules/@opencode-ai/plugin" ] || return 0
  local s=$root/warm.sock deadline=$((SECONDS + 600))
  mkdir -p "$root/warm/ws"
  tmux -S "$s" new-session -d -s warm -x 200 -y 50 -c "$root/warm/ws" "exec env -i HOME=$HOME PATH=/usr/bin:/bin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \
    CROSSCHAT_BIN=$bin CROSSCHAT_STATE=$root/warm/state PLUGIN_LOG_DIR=$root/logs \
    OPENCODE_CONFIG_CONTENT='{\"plugin\":[\"file://$repo/plugins/crosschat/opencode.js\"]}' $opencode_bin"
  while [ $SECONDS -lt "$deadline" ]; do
    if tmux -S "$s" capture-pane -p -t warm 2>/dev/null | grep -q 'Ask anything'; then
      tmux -S "$s" kill-server
      log "opencode: the scratch home is ready"
      return 0
    fi
    sleep 2
  done
  tmux -S "$s" kill-server 2>/dev/null || true
  fail "opencode: the scratch home showed no input within 600 s"
  return 1
}

start_opencode() {
  local d=$root/opencode
  opencode_warm || return 1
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

# omp_home_setup: the scratch home's omp agent folder, past its first run, its API key in the .env file omp reads
# (mode 0600, removed with the run), so the key is in no argument.
omp_home_setup() {
  local home=$scratch_home/.omp/agent
  [ ! -f "$home/config.yml" ] || return 0
  [ -x "$omp_bin" ] || { fail "omp: $omp_bin is no program"; return 1; }
  (umask 077; mkdir -p "$home"; printf '%s=%s\n' "$omp_key_var" "$omp_key" >"$home/.env")
  cat >"$home/config.yml" <<EOF
startup:
  setupWizard: false
  showSplash: false
  checkUpdate: false
EOF
}

# start_omp: omp in a tmux pane of its own, as a person starts it with the extension.
start_omp() {
  local d=$root/omp
  omp_home_setup || return 1
  mkdir -p "$d/ws"
  [ -d "$d/ws/.git" ] || git -C "$d/ws" init -q
  ws[omp]=$(cd "$d/ws" && pwd -P)
  sock[omp]=lp-omp-$$
  cat >"$d/launch.sh" <<EOF
#!/bin/bash
cd ${ws[omp]} || exit 1
exec env -i HOME=$HOME PATH=$root/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin USER=$USER TERM=xterm-256color LANG=en_US.UTF-8 \\
  CROSSCHAT_BIN=$bin CROSSCHAT_STATE=$state PLUGIN_LOG_DIR=$root/logs TMUX=\$TMUX TMUX_PANE=\$TMUX_PANE \\
  $omp_bin --model $omp_model -e $repo/plugins/crosschat/omp.js
EOF
  chmod +x "$d/launch.sh"
  tmux -L "${sock[omp]}" new-session -d -s chat -x 200 -y 50 "$d/launch.sh"
  started+=(omp)
}
# omp_told CHAT TEXT: a prompt for an omp chat, as a message.
omp_told() {
  "$bin" call "$1" "$2" >>"$root/proof.log" 2>&1 && return 0
  fail "omp: a message to $1 was refused"
  return 1
}

stop_sessions() {
  local e
  for e in "${started[@]}"; do tmux -L "${sock[$e]}" kill-server 2>/dev/null || true; done
  started=()
}
stop_all() {
  stop_sessions
  herdr_stop
  tmux -S "$root/tmux.sock" kill-server 2>/dev/null || true
  # a kill's finisher (`work finish`) and a schedule runner leave within a few seconds
  local left i own
  own=$(ps -o pgid= -p $$ | tr -d ' ')
  for i in $(seq 1 15); do
    sleep 1
    left=$(run_processes | awk -v g="$own" '$2 != g && $4 != "__omp_worker_daemon" { print $1 }')
    [ -z "$left" ] && break
  done
  # omp's own per-user daemon outlives its chats by minutes; this run's, known by its scratch HOME, is stopped here
  for i in $(run_processes | awk '$4 == "__omp_worker_daemon" { print $1 }'); do kill "$i" 2>/dev/null || true; done
  if [ -n "$left" ]; then
    fail "processes of the run outlived it, and are killed: $(for i in $left; do ps -o pid=,args= -p "$i" | cut -c1-160; done | tr '\n' '|')"
    for i in $left; do kill -KILL "$i" 2>/dev/null || true; done
  else
    pass "no process of the run left"
  fi
  # The login copies go whatever happens; the homes with their transcripts stay only when asked.
  rm -f "$root/codex/enginehome/auth.json" "$root/lifecycle/codex-home/auth.json" "$root/delivery/codex-home/auth.json" "$scratch_home/.omp/agent/.env"
  if [ -n "$need_claude" ] && ! "${signin[@]}" token >/dev/null; then fail "sign-in: the access token cannot be read, so the files were not searched"; fi
  if [ -n "$need_claude" ] && grep -rqF -D skip -f <("${signin[@]}" token) "$root" 2>/dev/null; then fail "sign-in: the access token is in a file under $root"; fi
  [ -n "${LIVE_PROOF_KEEP:-}" ] || rm -rf "$scratch_home" "$claude_home" "$root/codex/enginehome" "$root/lifecycle/codex-home" "$root/delivery/codex-home"
}
# herdr_start: a Herdr server of this run's own, its configuration, state and socket under $root/herdr; the panes it
# opens get its environment. No "herdr" command runs without that socket, so no other server is ever addressed.
herdr_start() {
  local d=$root/herdr i
  command -v herdr >/dev/null || { fail "herdr: herdr is not on PATH; not run"; return 1; }
  mkdir -p "$d" && chmod 700 "$d"
  (cd "$d" && exec "${clean[@]}" XDG_CONFIG_HOME="$d/config" XDG_STATE_HOME="$d/state" XDG_RUNTIME_DIR="$d" herdr server) >"$d/server.out" 2>&1 &
  herdr_pid=$!
  for i in $(seq 100); do
    "${clean[@]}" herdr workspace list >/dev/null 2>&1 && { pass "herdr: a private server answers at $herdr_sock"; return 0; }
    sleep 0.1
  done
  fail "herdr: the private server did not answer within 10 s: $(tail -5 "$d/server.out" | tr '\n' '|')"
  return 1
}
herdr_stop() {
  [ -n "$herdr_pid" ] || return 0
  local i
  "${clean[@]}" herdr server stop >>"$root/proof.log" 2>&1 || log "herdr server stop reported a failure"
  for i in $(seq 100); do kill -0 "$herdr_pid" 2>/dev/null || break; sleep 0.1; done
  if kill -0 "$herdr_pid" 2>/dev/null; then
    fail "herdr: the private server still ran after server stop; it is killed"
    kill -KILL "$herdr_pid" 2>/dev/null || true
  fi
  wait "$herdr_pid" 2>/dev/null || true
  herdr_pid=
}
# The one verdict, after the sessions are stopped.
finish() {
  local code=$?
  set +e
  trap '' INT TERM HUP
  stop_all
  local now
  now=$(settings_hash)
  log "the operator's settings.json sha256 after: $now"
  [ "$now" = "$settings_before" ] || log "NOTE settings.json changed between the start and $(date +%T); nothing here writes it, and it is left as it is"
  log "the log is at $root/proof.log"
  if [ "$code" -eq 0 ] && [ "$failures" -eq 0 ]; then log "live proof PASSED ($mode)"; exit 0; fi
  log "live proof FAILED: $failures check(s) ($mode)"
  [ "$code" -ne 0 ] || code=1
  exit "$code"
}
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

# input_shown ENGINE: the screen on stdin shows the chat's own input, by the marks around it; a menu, a dialog and
# a first-run screen have none of them.
input_shown() {
  sed $'s/\xc2\xa0/ /g' | case $1 in
    claude) awk '/^───/ { if (open) found = 1; rule = 1; open = 0; next } /^❯/ && rule { open = 1 } { rule = 0 } END { exit !found }' ;;
    codex) awk '/^ *$/ || /^───/ { if (open) found = 1; edge = 1; open = 0; next } /^›/ && !/^› *[0-9]+\./ && edge { open = 1 } { edge = 0 } END { exit !found }' ;;
    # An empty session's input says "Ask anything"; a session with turns shows only the box, its agent and model
    # line right above its foot. A permission panel is not the input.
    opencode) awk '/Ask anything/ { found = 1 } /Permission required/ { asked = 1 } /╹▀▀/ && agent { found = 1 } { agent = /┃ +[A-Za-z]+ · / } END { exit !(found && !asked) }' ;;
  esac
}
# screen_of ENGINE [CHAT]: the screen of a session this script started, or of the chat CHAT that crosschat started.
screen_of() { if [ -n "${2:-}" ]; then cx capture "$2" --tail 30; else tmux -L "${sock[$1]}" capture-pane -p -t chat; fi 2>/dev/null; }
# ready ENGINE SECONDS [CHAT]: waits until the chat's own input is on screen twice in a row; at any other screen
# nothing is typed and it fails.
ready() {
  local e=$1 chat=${3:-} deadline=$((SECONDS + $2)) screen='' seen=''
  local who=$e${chat:+ $chat}
  if [ "$e" = omp ]; then # its input is not told from its screen: its extension reported it, and it is idle
    if [ -n "$chat" ]; then state_in "$chat" idle "$2" && return 0
    else poll "$2" "select 1 from chat where engine='omp' and directory=$(sqlq "${ws[omp]}") and state='idle'" >/dev/null && return 0; fi
    fail "$who: not recorded as idle within $2 s. The screen: $(screen_of omp "$chat" | grep -v '^ *$' | tail -25 | tr '\n' '|')"
    return 1
  fi
  while [ $SECONDS -lt "$deadline" ]; do
    if ! screen=$(screen_of "$e" "$chat"); then fail "$who: its terminal is gone before its input showed; nothing was typed"; return 1; fi
    if input_shown "$e" <<<"$screen"; then
      [ -z "$seen" ] || return 0
      seen=1
    else
      seen=
    fi
    sleep 1
  done
  fail "$who: its input was not on screen within $2 s; nothing was typed. The screen: $(grep -v '^ *$' <<<"$screen" | tail -25 | tr '\n' '|')"
  return 1
}
# say ENGINE CHAT TEXT: types a line into a chat crosschat started, once its own input is on screen.
say() {
  ready "$1" 60 "$2" || return 1
  [ "$1" != omp ] || { omp_told "$2" "$3"; return; }
  cx keys --literal "$2" "$3" >/dev/null && sleep 1 && cx keys "$2" Enter >/dev/null && return 0
  fail "$1: crosschat keys could not type into $2"
  return 1
}
# chat_of engine: the running chat recorded for this engine's workspace.
chat_of() {
  q "select chat_id from chat where engine='$1' and directory=$(sqlq "${ws[$1]}") and state!='ended' order by updated_at desc limit 1"
}

# boot engine: first prompt, find its chat, name it lp{pid}-{engine}.
boot() {
  local e=$1 id sid
  type_in "$e" "Reply with the single word ready." || return 1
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
  # omp's model has no crosschat tool, only the command: who calls is then known from omp's shell alone.
  [ "$b" != omp ] || body="$ping. Reply now: run the shell command crosschat call ${name[$a]} $pong and then end your turn."
  local ask="Use your crosschat call tool (not a shell command) exactly once, with to=\"${name[$b]}\" and message=\"$body\". Do not wait for an answer. Then end your turn with the word sent."
  [ "$a" != omp ] || ask="Run this shell command exactly once: crosschat call ${name[$b]} '$body' . Then end your turn with the word sent."
  type_in "$a" "$ask" || return 0
  if delivered "$ping" 180; then pass "$a -> $b: ping delivered"; else fail "$a -> $b: ping not delivered ($(q "select from_chat, delivered_at, attempts, failed_reason from message where body like $(sqlq "%$ping%")"))"; return; fi
  # The ping's body names the pong word too: the pong is the message sent by b to a.
  if delivered "$pong" 240 "and from_chat=$(sqlq "$(chat_named "${name[$b]}")") and to_chat=$(sqlq "$(chat_named "${name[$a]}")")"; then pass "$b -> $a: pong delivered back"; else fail "$b -> $a: pong not delivered back"; fi
  # Let both turns finish before the next pair.
  local t=$SECONDS
  while [ $((SECONDS - t)) -lt 120 ] && [ -n "$(q "select 1 from chat where name in ($(sqlq "${name[$a]}"),$(sqlq "${name[$b]}")) and state='busy'")" ]; do sleep 3; done
}

busy() { # engine
  local e=$1 word=BUSYSEEN-$e-$$
  type_in "$e" "Run the shell command: sleep 30 . Then answer with the word slept." || return 0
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
  type_in codex "/quit" || return 0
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
# cx: crosschat in the clean environment; its workers and terminal panes inherit it.
cx() { "${clean[@]}" "$bin" "$@" 2>>"$root/proof.log"; }
# answered NAME WORD SECONDS: the chat's last answer holds WORD.
answered() {
  local deadline=$((SECONDS + $3))
  while [ $SECONDS -lt "$deadline" ]; do
    [ -n "$(q "select 1 from chat where name=$(sqlq "$1") and last_answer like $(sqlq "%$2%")")" ] && return 0
    sleep 2
  done
  return 1
}
col() { q "select $2 from chat where name=$(sqlq "$1")"; }
check() { # label command...
  local label=$1; shift
  if "$@"; then pass "lifecycle: $label"; else fail "lifecycle: $label"; fi
}
# first label command...: a mode's first check; when it fails the mode ends, so nothing more is typed.
first() {
  local before=$failures
  check "$@"
  [ "$failures" -eq "$before" ]
}
# held_by_dialog LABEL TEXT ENGINE DIR NEW_ARGS...: new --wait in DIR, a folder the engine was never told to trust,
# says the dialog TEXT holds the chat; the chat is then ended.
held_by_dialog() {
  local label=$1 text=$2 engine=$3 dir=$4 out code=0 n=$tag-dlg-$3; shift 4
  mkdir -p "$dir" && git -C "$dir" init -q
  out=$("${clean[@]}" "$bin" new --engine "$engine" --name "$n" --directory "$dir" --terminal "$term" --wait 30 "$@" 2>&1) || code=$?
  printf '%s\n' "$out" >>"$root/proof.log"
  if [ "$code" -ne 0 ] && grep -q 'a dialog holds it' <<<"$out" && grep -qF "$text" <<<"$out" && grep -qF "$text" <<<"$(cx capture "$n" || true)"; then
    pass "$label: new --wait names the dialog that holds the chat ($text)"
  else
    fail "$label: new --wait did not name the dialog \"$text\" (exit $code): $(tr '\n' '|' <<<"$out" | cut -c1-600) screen: $(cx capture "$n" --tail 30 2>&1 | grep -v '^ *$' | tr '\n' '|' | cut -c1-900)"
  fi
  cx end "$n" >>"$root/proof.log" || fail "$label: end of the chat held by a dialog refused"
}
# in_terminal CHAT: its pane is on this run's own tmux or Herdr server.
in_terminal() {
  local want="tmux:$root/tmux.sock:"
  [ "$term" = tmux ] || want="herdr:$herdr_sock:"
  [[ $(col "$1" terminal) == "$want"* ]]
}

lifecycle() {
  local cb=$claude_bin ws=$root/lifecycle/ws pane=$tag-pane head=$tag-head fork=$tag-fork id sid out pid
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  local args=(-- --plugin-dir "$repo/plugins/crosschat" --setting-sources project --permission-mode bypassPermissions --settings '{"skipDangerousModePermissionPrompt":true}')

  # A pane chat: new in a terminal with a prompt after "--", hooks bind its session to the minted chat (rule 8).
  cx new --name "$pane" --directory "$ws" --terminal "$term" --model "$claude_model" --bin "$cb" "Reply with the single word PANE-READY." "${args[@]}" >>"$root/proof.log" || { fail "lifecycle: new on $term refused"; return 0; }
  first "new on $term answers its prompt" answered "$pane" PANE-READY 180 || return 0
  token_unseen
  held_by_dialog lifecycle "Yes, I trust this" claude "$root/lifecycle/untrusted" --model "$claude_model" --bin "$cb" "Reply with the single word NEVER." "${args[@]}"
  check "the pane chat is in this run's own $term" in_terminal "$pane"
  id=$(col "$pane" chat_id); sid=$(col "$pane" session_id)
  check "the pane chat's session is its chat id (bound, not pending)" test "$sid" = "$id"
  out=$(cx resolve "$pane")
  check "resolve: $out" test "$(cut -f1,2,4,5 <<<"$out")" = "$id	claude	idle	pane"
  out=$(cx capture "$pane" || true)
  check "capture shows the answer" grep -q PANE-READY <<<"$out"
  say claude "$pane" "Reply with the single word KEYS-OK." || return 0
  check "keys typed a prompt that was answered" answered "$pane" KEYS-OK 120

  # Interrupt: a message row with interrupt set reaches a busy chat through its waker: Escape through its terminal (SIGINT would end the process).
  say claude "$pane" "Run the shell command: sleep 120 . Then answer with the word SLEPT." || return 0
  if poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='busy'" >/dev/null; then
    pid=$(col "$pane" host_pid)
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'Stop the sleep. Answer with the single word INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    if ! answered "$pane" INTERRUPTED 100; then
      fail "lifecycle: an interrupt message stops the busy turn and is answered"
      { q "select failed_reason from message where to_chat=$(sqlq "$id") and interrupt=1"; cx capture "$pane" --tail 30; } >>"$root/proof.log" 2>&1 || true
    else
      pass "lifecycle: an interrupt message stops the busy turn and is answered"
    fi
    check "the interrupted host process lives on" bash -c 'ps -p "$1" >/dev/null && test "$2" = "$1"' _ "$pid" "$(col "$pane" host_pid)"
  else
    fail "lifecycle: the pane chat never showed busy"
  fi

  # reload --effort: no in-place route for Claude Code, so the pane restarts resuming the same session; --then queued.
  # --env forces the restart: with function hooks on, --effort alone retunes in place.
  cx reload --chat "$pane" --effort low --env CROSSCHAT_PROOF=reload --then "Reply with the single word RELOADED." >>"$root/proof.log" || fail "lifecycle: reload refused"
  check "reload restarted the pane and the --then message was answered" answered "$pane" RELOADED 180
  check "reload kept the session and stored the effort" test "$(col "$pane" "session_id || ' ' || effort || ' ' || state")" = "$sid low idle"
  check "the restarted process runs with --effort low" bash -c 'ps -o args= -p "$1" | grep -qF -- "--effort low"' _ "$(col "$pane" host_pid)"

  # kill, unkill, kill: the finisher stops the idle chat and closes its window.
  say claude "$pane" "Run the shell command: sleep 15 . Then answer with the word SLEPT-TWO." || return 0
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
  check "open used this run's own $term" in_terminal "$head"
  # Mail waiting when a session starts reaches it as context, not a turn (the start drain): call once the new process has started.
  poll 120 "select 1 from chat where name=$(sqlq "$head") and state='idle' and host_pid not in (0, ${pid:-0})" >/dev/null || fail "lifecycle: the opened chat's process never started"
  cx call "$head" "Reply with the single word OPENED-OK." >>"$root/proof.log"
  check "the opened chat answers in its pane" answered "$head" OPENED-OK 180
  cx end "$head" >>"$root/proof.log"
  check "end ends the chat as ended" test "$(col "$head" "state || ' ' || end_reason")" = "ended ended"
  cx kill "$fork" >>"$root/proof.log"
  check "kill of an idle headless chat ends it at once" test "$(col "$fork" "state || ' ' || end_reason")" = "ended killed"
}

# tool_said TRANSCRIPT TEXT SECONDS: a command the chat ran printed TEXT; the prompt that named it does not count.
tool_said() {
  local deadline=$((SECONDS + $3))
  while [ $SECONDS -lt "$deadline" ]; do
    [ -z "$(jq -r --arg t "$2" 'select(.type == "user") | .message.content | arrays | .[] | select(.type == "tool_result")
      | select(.content | tostring | contains($t)) | "said"' "$1" 2>/dev/null)" ] || return 0
    sleep 1
  done
  return 1
}

# ---- module: the function-hook module's ops on a running pane chat (spec section 18.4) ----
module() {
  local cb=$claude_bin ws=$root/module/ws mod=$tag-mod id pid out home
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  local args=(-- --plugin-dir "$repo/plugins/crosschat" --setting-sources project --permission-mode bypassPermissions --settings '{"skipDangerousModePermissionPrompt":true}')
  cx new --name "$mod" --directory "$ws" --terminal tmux --model "$claude_model" --bin "$cb" --env CLAUDE_CODE_ENABLE_FUNCTION_HOOKS=1 --env CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1 "Reply with the single word MOD-READY." "${args[@]}" >>"$root/proof.log" || { fail "module: new on tmux refused"; return 0; }
  first "module: the chat answers with function hooks on" answered "$mod" MOD-READY 180 || return 0
  token_unseen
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
  check "module: the retune left the home's defaults as they were" bash -c 'jq -e "(has(\"model\") or has(\"effortLevel\") or has(\"modelSettings\")) | not" "$1" >/dev/null' _ "$claude_home/settings.json"

  say claude "$mod" "Run the shell command: sleep 120 . Then answer with the word SLEPT." || return 0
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
  say claude "$mod" "/crosschat:schedule ls" || return 0
  # the screen folds a command's output away: the transcript holds it
  check "module: /crosschat:schedule runs the plugin's own binary" tool_said "$(col "$mod" transcript_path)" "no schedules" 40

  cx kill "$mod" >>"$root/proof.log"
  poll 60 "select 1 from chat where chat_id=$(sqlq "$id") and state='ended' and end_reason='killed'" >/dev/null || true
  check "module: kill ends the chat as killed" test "$(col "$mod" end_reason)" = killed
  check "module: the stop op ran in the chat's own process" test "$(q "select count(*) from op where chat_id=$(sqlq "$id") and kind='stop' and done_at>0 and error=''")" = 1
  check "module: the killed chat's process is gone" bash -c '! ps -p "$1" >/dev/null' _ "$pid"
}

if [ "$mode" = module ]; then
  module
  log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
  exit 0
fi

# ---- messaging: call --then order, ask, watch, schedule, status --summary/--ask on a headless chat ----
# join: chats that were open before crosschat was installed. Each engine starts without it and answers once; then
# crosschat is put in place. Claude Code loads it by itself when mail waits, Codex when `join` restarts it.
join_mode() {
  local plug=$root/join/plugin home=$root/codex/enginehome engines=(claude codex) e id sid out pid
  mkdir -p "$plug/.claude-plugin"
  echo '{"name":"crosschat","version":"0.0.1","description":"before the install"}' >"$plug/.claude-plugin/plugin.json"
  stop_sessions
  start_bare_claude "$plug"
  mkdir -p "$root/codex/ws" "$home"
  rm -f "$home/config.toml"
  codex_home_setup "$home" "$(cd "$root/codex/ws" && pwd -P)"
  cp "$home/config.toml" "$root/join/config.toml"; mv "$home/hooks.json" "$root/join/hooks.json"
  sed '/^\[mcp_servers/,$d' "$root/join/config.toml" >"$home/config.toml"
  start_codex
  for e in "${engines[@]}"; do
    type_in "$e" "Reply with the single word EARLY." || continue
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
  local cb=$claude_bin ws=$root/messaging/ws m=$tag-msg out code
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

  # call --wake to a closed chat: one headless turn answers it, and the chat is closed again.
  cx end "$m" >>"$root/proof.log" || fail "messaging: end refused"
  check "messaging: the chat is closed" test "$(col "$m" state)" = ended
  cx call "$m" "Reply with the single word WOKEN-OK." --wake >>"$root/proof.log" || fail "messaging: call --wake refused"
  check "messaging: call --wake to a closed chat gets its answer" answered "$m" WOKEN-OK 180
  poll 60 "select 1 from chat where name=$(sqlq "$m") and state='ended'" >/dev/null || true
  check "messaging: the woken chat is closed again" test "$(col "$m" state)" = ended
}

# ---- lifecycle on Codex: the same verbs, Codex's command lines (spec section 18.2) ----
lifecycle_codex() {
  local ws=$root/lifecycle/codex-ws home=$root/lifecycle/codex-home pane=$tag-cpane head=$tag-chead fork=$tag-cfork wait=$tag-cwait id sid out pid idx
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  codex_home_setup "$home" "$ws"
  idx=$home/session_index.jsonl
  local args=(-- --dangerously-bypass-hook-trust --disable memories)

  # A pane chat: new on tmux; its thread id is unknown until the first hook binds it to the minted chat (rule 8).
  cx new --engine codex --name "$pane" --directory "$ws" --home "$home" --terminal "$term" --model "$codex_model" --bin "$codex_bin" "Reply with the single word PANE-READY." "${args[@]}" >>"$root/proof.log" || { fail "lifecycle codex: new on $term refused"; return 0; }
  first "codex: new on $term answers its prompt" answered "$pane" PANE-READY 180 || return 0
  held_by_dialog "lifecycle codex" "Trust this folder?" codex "$root/lifecycle/codex-untrusted" --home "$home" --model "$codex_model" --bin "$codex_bin" "Reply with the single word NEVER." "${args[@]}"
  check "codex: the pane chat is in this run's own $term" in_terminal "$pane"
  id=$(col "$pane" chat_id); sid=$(col "$pane" session_id)
  check "codex: the first hook bound the thread to the minted chat (session $sid is no pending id and no chat id)" bash -c '[[ $1 != pending:* && $1 != "$2" && $1 =~ ^[0-9a-f-]{36}$ ]]' _ "$sid" "$id"
  out=$(cx resolve "$pane")
  check "codex: resolve: $out" test "$(cut -f1,2,4,5 <<<"$out")" = "$id	codex	idle	pane"
  out=$(cx capture "$pane" || true)
  check "codex: capture shows the answer" grep -q PANE-READY <<<"$out"
  say codex "$pane" "Reply with the single word KEYS-OK." || return 0
  check "codex: keys typed a prompt that was answered" answered "$pane" KEYS-OK 120

  # name: one whole line appended to the session index under its lock, by thread UUID.
  out=$(cx name "$pane-n" --chat "$id" || true)
  check "codex: name of a running chat writes the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"
  check "codex: the session index's last line for the thread holds the name" bash -c 'jq -rs --arg s "$2" "[.[] | select(.id == \$s)] | last | .thread_name" "$1" | grep -qx -- "$3"' _ "$idx" "$sid" "$pane-n"
  check "codex: every session index line is whole JSON" bash -c 'jq -e . "$1" >/dev/null' _ "$idx"
  cx name "$pane" --chat "$id" >>"$root/proof.log" || fail "lifecycle codex: renaming back refused"

  # Interrupt: the chat's app server ends the turn; no key is sent.
  say codex "$pane" "Run the shell command: sleep 120 . Then answer with the word SLEPT." || return 0
  if poll 60 "select 1 from chat where name=$(sqlq "$pane") and state='busy'" >/dev/null; then
    pid=$(col "$pane" host_pid)
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'Stop the sleep. Answer with the single word INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    check "codex: an interrupt message stops the busy turn and is answered" answered "$pane" INTERRUPTED 120
    check "codex: the interrupted host process lives on" bash -c 'ps -p "$1" >/dev/null && test "$2" = "$1"' _ "$pid" "$(col "$pane" host_pid)"
  else
    fail "lifecycle codex: the pane chat never showed busy"
  fi

  # reload --effort: the chat's app server retunes the thread in place, so its process lives on; --then queued.
  cx reload --chat "$pane" --effort high --then "Reply with the single word RELOADED." >>"$root/proof.log" || fail "lifecycle codex: reload refused"
  check "codex: reload answered the --then message" answered "$pane" RELOADED 180
  check "codex: reload kept the thread and stored the effort" test "$(col "$pane" "session_id || ' ' || effort || ' ' || state")" = "$sid high idle"
  check "codex: reload kept the process" test "$(col "$pane" host_pid)" = "$pid"
  check "codex: the answered turn ran with the effort" bash -c 'f=$(find "$1/sessions" -name "*$2.jsonl"); [ "$(jq -r "select(.type == \"turn_context\") | .payload.effort" "$f" | tail -n 1)" = high ]' _ "$home" "$sid"

  # An interactive fork: codex fork {thread}, bound to its own chat by the first hook.
  cx branch --chat "$pane" --name "$fork" --terminal "$term" "Which single word did you answer to my very first request? Reply with it and nothing else." >>"$root/proof.log" || fail "lifecycle codex: branch refused"
  check "codex: branch in a pane forks the conversation" answered "$fork" PANE-READY 180
  check "codex: the fork has its own thread and its parent" test "$(col "$fork" "session_id != '$sid' and session_id not like 'pending:%' and parent_chat = $(sqlq "$id")")" = 1
  cx kill "$fork" >>"$root/proof.log" || true

  # waiting: a permission request in a read-only sandbox.
  cx new --engine codex --name "$wait" --directory "$ws" --home "$home" --terminal "$term" --model "$codex_model" --bin "$codex_bin" "Run the shell command: touch $root/lifecycle/outside-$$ . It may need your approval. Then answer with the word TOUCHED." -- --dangerously-bypass-hook-trust --disable memories -a on-request -s read-only >>"$root/proof.log" || fail "lifecycle codex: new for the permission check refused"
  # Enter approves the request, so it is pressed only once the request is recorded.
  if first "codex: a permission request records waiting for permission" poll 180 "select 1 from chat where name=$(sqlq "$wait") and state='waiting' and waiting_for='permission'"; then
    cx keys "$wait" Enter >/dev/null
    check "codex: approving ends the wait and the turn is answered" answered "$wait" TOUCHED 120
  fi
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
  check "codex: open used this run's own $term" in_terminal "$head"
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
  opencode_warm || return 0
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  [ -d "$ws/.git" ] || git -C "$ws" init -q
  # bash asks except sleep, so a permission prompt can be waited on and a long turn runs unasked.
  cfg='{"plugin":["file://'$repo'/plugins/crosschat/opencode.js"],"permission":{"bash":{"*":"ask","sleep *":"allow"}}}'
  local args=(--env "OPENCODE_CONFIG_CONTENT=$cfg" --model "$opencode_model" --bin "$opencode_bin")

  # A pane chat: new on tmux with a prompt, the plugin binds its session to the minted chat (rule 8).
  cx new --engine opencode --name "$pane" --directory "$ws" --terminal tmux "${args[@]}" "Reply with the single word PANE-READY." >>"$root/proof.log" || fail "lifecycle opencode: new on tmux refused"
  first "opencode: new on tmux answers its prompt" answered "$pane" PANE-READY 180 || return 0
  id=$(col "$pane" chat_id); sid=$(col "$pane" session_id)
  check "opencode: the pane chat is bound to a real session" test "$(col "$pane" "session_id not like 'pending:%' and hosting = 'pane'")" = 1

  # name: op rename sets the session's own title through the plugin.
  out=$(cx name "$tag-orenamed" --chat "$id" || true)
  check "opencode: name sets the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"

  # waiting: a permission prompt is a waiting chat until it is answered.
  say opencode "$tag-orenamed" "Run the shell command: echo WAIT-OK" || return 0
  if first "opencode: a permission prompt makes the chat waiting for permission" poll 90 "select 1 from chat where chat_id=$(sqlq "$id") and state='waiting' and waiting_for='permission'"; then
    cx keys "$tag-orenamed" Enter >/dev/null
    check "opencode: answering the permission ends the wait and the turn answers" answered "$tag-orenamed" WAIT-OK 120
  fi

  # Interrupt: the plugin aborts the session and acks once it is idle; the mail follows.
  say opencode "$tag-orenamed" "Run the shell command: sleep 120 . Then answer with the word SLEPT." || return 0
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

lifecycle_omp() {
  local ws=$root/lifecycle/omp-ws pane=$tag-mpane head=$tag-mhead fork=$tag-mfork id sid out pid
  omp_home_setup || return 0
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P)
  [ -d "$ws/.git" ] || git -C "$ws" init -q
  local args=(--model "$omp_model" --bin "$omp_bin")

  # omp keeps its own context: a start that would change it is refused by name.
  out=$("${clean[@]}" "$bin" new --engine omp --name "$tag-mrefused" --directory "$ws" --terminal tmux "${args[@]}" -- --system-prompt "Be brief." 2>&1 || true)
  check "omp: a system prompt of its own is refused: $out" grep -q 'omp cannot start with --system-prompt' <<<"$out"

  # A pane chat: new on tmux with a prompt; crosschat's own copy of the extension reports it under the minted chat.
  cx new --engine omp --name "$pane" --directory "$ws" --terminal tmux "${args[@]}" "Reply with the single word PANE-READY." -- --approval-mode always-ask >>"$root/proof.log" || fail "lifecycle omp: new on tmux refused"
  first "omp: new on tmux answers its prompt" answered "$pane" PANE-READY 180 || return 0
  id=$(col "$pane" chat_id)
  check "omp: the pane chat is bound to a real session" test "$(col "$pane" "session_id not like 'pending:%' and hosting = 'pane'")" = 1

  # name: op rename sets the session's own title through the extension.
  out=$(cx name "$tag-mrenamed" --chat "$id" || true)
  check "omp: name sets the engine's title: $out" bash -c 'grep -q "title is set too" <<<"$1"' _ "$out"

  # waiting: an approval dialog is a waiting chat until it is answered; its first choice is Approve.
  say omp "$tag-mrenamed" "Run the shell command: echo WAIT-OK" || return 0
  first "omp: an approval makes the chat waiting for permission" state_waiting "$id" || return 0
  cx keys "$tag-mrenamed" Enter >/dev/null
  check "omp: answering the approval ends the wait and the turn answers" answered "$tag-mrenamed" WAIT-OK 120

  # Interrupt: the extension aborts the turn and answers once the session is idle; the mail follows.
  say omp "$tag-mrenamed" "Run the shell command: sleep 120 . Then answer with the word SLEPT." || return 0
  first "omp: the long command asks too" state_waiting "$id" || return 0
  cx keys "$tag-mrenamed" Enter >/dev/null
  if state_in "$tag-mrenamed" busy 60; then
    pid=$(col "$tag-mrenamed" host_pid)
    q "insert into message(to_chat, from_chat, from_label, body, awaits_answer, created_at, after_id, interrupt, schedule_id) values ($(sqlq "$id"), '', 'live-proof', 'Stop the sleep. Answer with the single word INTERRUPTED.', 0, $(date +%s)000, 0, 1, 0)"
    check "omp: an interrupt message stops the busy turn and is answered" answered "$tag-mrenamed" INTERRUPTED 120
    check "omp: the interrupted host process lives on" bash -c 'ps -p "$1" >/dev/null' _ "$pid"
  else
    fail "lifecycle omp: the pane chat never showed busy"
  fi

  # kill: omp is stopped through its own exit.
  pid=$(col "$tag-mrenamed" host_pid)
  cx kill "$tag-mrenamed" >>"$root/proof.log"
  poll 90 "select 1 from chat where chat_id=$(sqlq "$id") and state='ended'" >/dev/null || true
  check "omp: kill ends the chat as killed" test "$(col "$tag-mrenamed" end_reason)" = killed
  check "omp: the killed chat's process is gone" bash -c '! ps -p "$1" >/dev/null' _ "$pid"

  # A headless chat: each message is one omp -p turn.
  cx new --engine omp --name "$head" --directory "$ws" --terminal none "${args[@]}" "Reply with the single word HEAD-OK." >>"$root/proof.log" || fail "lifecycle omp: new headless refused"
  check "omp: new headless answers its prompt" answered "$head" HEAD-OK 180
  check "omp: the headless chat is idle between turns, its session real" test "$(col "$head" "state || ' ' || hosting || ' ' || prompt_count || ' ' || (session_id not like 'pending:%')")" = "idle headless 1 1"
  sid=$(col "$head" session_id)
  cx call "$head" "Reply with the single word HEAD-TWO." >>"$root/proof.log"
  check "omp: a message to the headless chat runs a resumed turn" answered "$head" HEAD-TWO 180
  check "omp: the resumed turn kept the session" test "$(col "$head" session_id)" = "$sid"

  cx branch --chat "$head" --name "$fork" --terminal none "Which two words did you answer before? Reply with them joined by a plus sign." >>"$root/proof.log" || fail "lifecycle omp: branch refused"
  check "omp: a headless branch forks the conversation" answered "$fork" HEAD-OK+HEAD-TWO 180
  check "omp: the fork has its own session and its parent" test "$(col "$fork" "session_id != '$sid' and parent_chat = $(sqlq "$(col "$head" chat_id)")")" = 1

  # open the headless chat in a window: omp --resume {session}; end stops it.
  pid=$(col "$head" host_pid)
  cx open "$head" >>"$root/proof.log" || fail "lifecycle omp: open of the headless chat refused"
  check "omp: open moved the headless chat into a pane" test "$(col "$head" hosting)" = pane
  poll 120 "select 1 from chat where name=$(sqlq "$head") and state='idle' and host_pid not in (0, ${pid:-0})" >/dev/null || fail "lifecycle omp: the opened chat's process never started"
  cx call "$head" "Reply with the single word OPENED-OK." >>"$root/proof.log"
  check "omp: the opened chat answers in its pane" answered "$head" OPENED-OK 180
  cx end "$head" >>"$root/proof.log"
  check "omp: end ends the chat as ended" test "$(col "$head" "state || ' ' || end_reason")" = "ended ended"
  cx kill "$fork" >>"$root/proof.log"
  check "omp: kill of an idle headless chat ends it at once" test "$(col "$fork" "state || ' ' || end_reason")" = "ended killed"
}
state_waiting() { poll 90 "select 1 from chat where chat_id=$(sqlq "$1") and state='waiting' and waiting_for='permission'" >/dev/null; }

# ---- delivery: what each engine's own interface takes, told from its own transcript and from every tmux call ----
# told ENGINE CHAT: the person's prompts the engine itself holds for the chat, as text.
told() {
  local sid
  sid=$(col "$2" session_id)
  case $1 in
    claude) find "$claude_home/projects" -name "$sid.jsonl" -exec cat {} + | jq -r 'select((.type == "user" and .isSidechain != true) or (.type == "attachment" and .attachment.type == "queued_command")) | (.message.content // .attachment.prompt) | if type == "string" then . else .[] | .text? // empty end' ;;
    codex) find "$root/delivery/codex-home/sessions" -name "*$sid.jsonl" -exec cat {} + | jq -r 'select(.type == "response_item" and .payload.role == "user") | .payload.content[].text? // empty' ;;
    opencode) sqlite3 "$scratch_home/.local/share/opencode/opencode.db" "select json_extract(p.data, '$.text') from part p join message m on m.id = p.message_id where p.session_id = $(sqlq "$sid") and json_extract(m.data, '$.role') = 'user' and json_extract(p.data, '$.type') = 'text'" ;;
    omp) find "$scratch_home/.omp/agent/sessions" -name "*_$sid.jsonl" -exec cat {} + | jq -r 'select(.type == "message" and .message.role == "user") | .message.content | if type == "string" then . else .[] | .text? // empty end' ;;
  esac
}
# state_in CHAT STATE SECONDS
state_in() { poll "$3" "select 1 from chat where name=$(sqlq "$1") and state='$2'" >/dev/null; }
# each_once ENGINE CHAT KIND: the marks KIND-1..10 are each in the engine's transcript exactly once, and nothing was typed.
each_once() {
  local e=$1 n=$2 kind=$3 want got='' deadline=$((SECONDS + 240))
  want=$(for i in $(seq 10); do echo "1 MARK-$kind-$i"; done | sort)
  while [ $SECONDS -lt $deadline ]; do
    got=$(told "$e" "$n" | grep -oE "MARK-$kind-[0-9]+" | sort | uniq -c | sed 's/^ *//' | sort || true)
    if [ "$(grep -c . <<<"$got")" = 10 ] && state_in "$n" idle 5; then break; fi
    sleep 2
  done
  sleep 3 # a second copy would come from a retry
  got=$(told "$e" "$n" | grep -oE "MARK-$kind-[0-9]+" | sort | uniq -c | sed 's/^ *//' | sort || true)
  if [ "$got" = "$want" ]; then pass "delivery $e: 10 messages to a chat that is $kind arrived once each"
  else fail "delivery $e: of 10 messages to a chat that is $kind arrived: $(tr '\n' ' ' <<<"$got"); $(q "select message_id, delivered_at > 0, attempts, failed_reason from message where body like '%MARK-$kind-%'" | tr '\n' ' ')"; fi
  if [ -s "$root/typed" ]; then fail "delivery $e: typed into a pane while $kind: $(head -c 600 "$root/typed" | tr '\n' '|')"
  else pass "delivery $e: no key was typed ($kind)"; fi
}
mark() { cx call "$1" "MARK-$2-$3: reply with the single word ok and run nothing." >>"$root/proof.log" || fail "delivery: message $3 to $1 ($2) refused"; }
long_turn() { # ENGINE CHAT
  cx call "$2" "Run the shell command: sleep 45 . Wait for it, then reply with the single word slept." >>"$root/proof.log"
  state_in "$2" busy 60 || { fail "delivery $1: the chat never got busy"; return 1; }
  sleep 6 # into the command itself
}
delivery() { # ENGINE
  local e=$1 n=$tag-d-$1 ws=$root/delivery/$1-ws i before
  mkdir -p "$ws" && ws=$(cd "$ws" && pwd -P) && git -C "$ws" init -q
  : >"$root/typed"
  case $e in
    claude) cx new --name "$n" --directory "$ws" --terminal tmux --model "$claude_model" --bin "$claude_bin" -- --plugin-dir "$repo/plugins/crosschat" --setting-sources project --permission-mode bypassPermissions --settings '{"skipDangerousModePermissionPrompt":true}' ;;
    codex) codex_home_setup "$root/delivery/codex-home" "$ws"
      cx new --engine codex --name "$n" --directory "$ws" --home "$root/delivery/codex-home" --terminal tmux --model "$codex_model" --bin "$codex_bin" -- --dangerously-bypass-hook-trust --disable memories ;;
    opencode) opencode_warm || return 0
      cx new --engine opencode --name "$n" --directory "$ws" --terminal tmux --env "OPENCODE_CONFIG_CONTENT={\"plugin\":[\"file://$repo/plugins/crosschat/opencode.js\"]}" --model "$opencode_model" --bin "$opencode_bin" ;;
    omp) omp_home_setup || return 0
      cx new --engine omp --name "$n" --directory "$ws" --terminal tmux --model "$omp_model" --bin "$omp_bin" ;;
  esac >>"$root/proof.log" || { fail "delivery $e: new refused"; return 0; }
  ready "$e" 90 "$n" || return 0
  : >"$root/typed"
  for i in $(seq 10); do mark "$n" fresh "$i"; done
  each_once "$e" "$n" fresh
  for i in $(seq 10); do state_in "$n" idle 60 || true; before=$(col "$n" prompt_count); mark "$n" idle "$i"; poll 60 "select prompt_count > $before from chat where name=$(sqlq "$n")" >/dev/null || true; done
  each_once "$e" "$n" idle
  long_turn "$e" "$n" || return 0
  for i in $(seq 10); do mark "$n" busy "$i"; done
  each_once "$e" "$n" busy
  long_turn "$e" "$n" || return 0
  # a person's Escape: the one key of this mode, not crosschat's own (OpenCode asks for a second one)
  cx keys "$n" Escape >/dev/null; [ "$e" != opencode ] || { sleep 0.5; cx keys "$n" Escape >/dev/null; }
  sleep 4
  : >"$root/typed"
  for i in $(seq 10); do mark "$n" interrupted "$i"; done
  each_once "$e" "$n" interrupted
  cx end "$n" >>"$root/proof.log" || fail "delivery $e: end refused"
}

case $mode in delivery*)
  # Every tmux command of crosschat goes through this stand-in, which notes the ones that write into a pane.
  rm -f "$root/bin/tmux" # of an earlier run in this folder: it would name itself
  hash -r
  tmux_real=$(command -v tmux)
  { echo '#!/bin/bash'; printf 'case " $* " in *" send-keys "*|*" paste-buffer "*|*" set-buffer "*|*" load-buffer "*) printf "%%s\\n" "$*" >>%q ;; esac\nexec %q "$@"\n' "$root/typed" "$tmux_real"; } >"$root/bin/tmux"
  chmod 700 "$root/bin/tmux"
  case $mode in delivery) for e in claude codex opencode ${omp_on:+omp}; do delivery "$e"; done ;; *) delivery "${mode#delivery-}" ;; esac
  exit 0 ;;
esac

if [ "$mode" = messaging ] || [ "$mode" = join ]; then
  case $mode in join) join_mode ;; *) messaging ;; esac
  exit 0
fi

if [ "$mode" = lifecycle-opencode ]; then
  lifecycle_opencode
  exit 0
fi
if [ "$mode" = lifecycle-omp ]; then
  lifecycle_omp
  exit 0
fi

if [ "$mode" = lifecycle ] || [ "$mode" = lifecycle-codex ] || [ "$mode" = lifecycle-herdr ]; then
  [ "$mode" != lifecycle-herdr ] || herdr_start || exit 1
  [ "$mode" = lifecycle-codex ] || lifecycle
  lifecycle_codex
  log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
  exit 0
fi

engines=(claude codex opencode ${omp_on:+omp})
[ -n "$omp_on" ] || case $mode in matrix|full) log "NOTE omp is left out: OMP_MODEL and OMP_KEY_VAR are not both set" ;; esac
[ "$mode" = full ] && mode=matrix && full=1
[ "$mode" = matrix ] || engines=("$mode")
up=()
for e in "${engines[@]}"; do if "start_$e"; then up+=("$e"); fi; done
for e in "${up[@]}"; do boot "$e" || true; done
token_unseen
for e in "${engines[@]}"; do [ -n "${name[$e]:-}" ] && shell_round_trip "$e"; done

if [ "$mode" = matrix ]; then
  listed=$("$bin" ls --all --json 2>>"$root/proof.log" | jq -r '[.chats[] | select(.name | startswith("'"$tag"'")) | .engine] | sort | unique | join(",")' || true)
  [ "$listed" = "$(printf '%s\n' "${engines[@]}" | sort | paste -sd, -)" ] && pass "crosschat ls lists every engine: $listed" || fail "crosschat ls lists engines '$listed'"
  for a in "${engines[@]}"; do
    for b in "${engines[@]}"; do
      [ "$a" = "$b" ] || [ -z "${name[$a]:-}" ] || [ -z "${name[$b]:-}" ] || pair "$a" "$b"
    done
  done
  for e in "${engines[@]}"; do [ -n "${name[$e]:-}" ] && busy "$e"; done
  [ -n "${name[codex]:-}" ] && ended_codex
  report=$("$bin" doctor 2>&1 || true)
  printf '%s\n' "$report" >>"$root/proof.log"
  bad=$(grep -E '^(WARN|FAIL) ' <<<"$report" || true)
  [ -z "$bad" ] && pass "doctor clean" || fail "doctor: $(tr '\n' '|' <<<"$bad")"
fi

[ -z "${full:-}" ] || { stop_sessions; lifecycle; lifecycle_codex; lifecycle_opencode; [ -z "$omp_on" ] || lifecycle_omp; messaging; module; join_mode; }
log "messages: $(q "select count(*), sum(delivered_at>0) from message")"
exit 0
