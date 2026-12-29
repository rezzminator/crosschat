#!/usr/bin/env bash
# Signs a Claude Code whose config home is a throwaway one in with the login of another home, for scripts/live-proof.sh.
# The login is read read-only and only its access token leaves it, on file descriptor 3: never argv, environment or a
# file, and never the refresh token, so the login can be neither written nor rotated away.
# Usage: claude-signin.sh LOGIN_HOME LOGIN_DIR {token|left|CLAUDE_BINARY [ARG...]}
#   LOGIN_HOME the login's $HOME, LOGIN_DIR its Claude config home; token prints the access token, left the whole
#   minutes it still lives, anything else is run signed in.
set -euo pipefail
[ $# -ge 3 ] || { sed -n '5,7p' "$0" >&2; exit 2; }
login_home=$1 login_dir=$2 cmd=$3
shift 3

# The credentials document: the file in the login's config home, on macOS else its keychain item.
login() {
  local service='Claude Code-credentials'
  if [ -f "$login_dir/.credentials.json" ]; then cat "$login_dir/.credentials.json"; return; fi
  [ "$(uname -s)" = Darwin ] || { echo "claude-signin: no $login_dir/.credentials.json" >&2; return 1; }
  [ "$login_dir" = "$login_home/.claude" ] || service+=-$(printf %s "$login_dir" | shasum -a 256 | cut -c1-8)
  HOME=$login_home security find-generic-password -s "$service" -w
}
token() { login | jq -ej '.claudeAiOauth.accessToken | strings | select(length > 0)'; }
left() { login | jq -e '.claudeAiOauth.expiresAt | numbers / 1000 - now | . / 60 | floor'; }
field() { login | jq -r ".claudeAiOauth | $1"; }

case $cmd in
  token) token ;;
  left) left ;;
  *)
    minutes=$(left) || { echo "claude-signin: the login in $login_dir cannot be read; $cmd is not started" >&2; exit 1; }
    [ "$minutes" -ge 10 ] || { echo "claude-signin: the login has $minutes min left, under 10; $cmd is not started" >&2; exit 1; }
    exec 3< <(token)
    export CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR=3
    CLAUDE_CODE_OAUTH_SCOPES=$(field '.scopes // [] | join(" ")')
    CLAUDE_CODE_SUBSCRIPTION_TYPE=$(field '.subscriptionType // ""')
    CLAUDE_CODE_RATE_LIMIT_TIER=$(field '.rateLimitTier // ""')
    export CLAUDE_CODE_OAUTH_SCOPES CLAUDE_CODE_SUBSCRIPTION_TYPE CLAUDE_CODE_RATE_LIMIT_TIER
    exec "$cmd" "$@"
    ;;
esac
