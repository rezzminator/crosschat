#!/usr/bin/env bash
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
case "${1-}" in ''|--release) ;; *) echo 'usage: release-check.sh [--release]' >&2; exit 2;; esac
python3 - <<'PY'
import json,pathlib,re
root=pathlib.Path('.')
plugin=root/'plugins/crosschat'
manifest=json.loads((plugin/'.claude-plugin/plugin.json').read_text())
version=(root/'VERSION').read_text().strip()
assert version and version==manifest['version'], 'VERSION and plugin.json disagree'
codex=json.loads((plugin/'.codex-plugin/plugin.json').read_text())
for name,doc in [('.codex-plugin/plugin.json',codex),('package.json',json.loads((plugin/'package.json').read_text()))]:
    assert doc['version']==version, f'VERSION and {name} disagree'
server=manifest.get('mcpServers', {}).get('crosschat', {})
assert (server.get('command'),server.get('args')) == ('${CLAUDE_PLUGIN_ROOT}/libexec/crosschat',['mcp','--engine','claude']), 'plugin.json must register the crosschat MCP door'
assert (codex.get('mcpServers'),codex.get('hooks'),codex.get('skills'))==('./mcp.json','./hooks/codex-hooks.json','./skills/'), '.codex-plugin/plugin.json must name ./mcp.json, ./hooks/codex-hooks.json and ./skills/'
codex_server=json.loads((plugin/'mcp.json').read_text())['mcpServers']['crosschat']
assert {k:codex_server.get(k) for k in ('command','args','cwd')}=={'command':'./libexec/crosschat','args':['mcp','--engine','codex'],'cwd':'./'}, 'mcp.json must register the crosschat MCP door'
assert {'CROSSCHAT_STATE','XDG_STATE_HOME','PLUGIN_LOG_DIR','CROSSCHAT_HOME','CROSSCHAT_BIN','CODEX_HOME'}<=set(codex_server.get('env_vars',[])), 'mcp.json must forward the state, log, launcher and Codex home variables to the MCP child'
for name in ['hooks/hooks.json','hooks/codex-hooks.json','opencode.js','omp.js','log.js','tools.js']:
    assert (plugin/name).is_file(), f'plugins/crosschat/{name} is missing'
shipped=json.loads((plugin/'package.json').read_text())['files']
assert {'opencode.js','omp.js','log.js','tools.js','libexec'}<=set(shipped), 'package.json must ship opencode.js, omp.js, the log.js and tools.js both read, and libexec'
assert re.fullmatch(r'[0-9A-Za-z._+-]+',version) and version not in ('.','..'), 'unsafe version'
sums=(plugin/'libexec/SHA256SUMS').read_text().splitlines()
expected={f'crosschat_{version}_{os}_{arch}' for os in ['linux','darwin'] for arch in ['amd64','arm64']}
parsed={}
for line in sums:
    checksum,asset=line.split()
    assert re.fullmatch(r'[0-9a-f]{64}',checksum),f'invalid checksum for {asset}'
    assert asset not in parsed,f'duplicate checksum for {asset}'
    parsed[asset]=checksum
assert set(parsed)==expected,'SHA256SUMS does not contain exactly the four versioned release assets'
print(f'release-check: version/metadata PASS {version}')
PY
if [[ "${1-}" == --release ]]; then
  temporary=$(mktemp -d)
  trap 'rm -rf "$temporary"' EXIT
  scripts/build-release.sh --out "$temporary"
  diff -u plugins/crosschat/libexec/SHA256SUMS "$temporary/SHA256SUMS"
fi
