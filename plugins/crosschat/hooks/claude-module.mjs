// crosschat's Claude Code function-hook module, which Claude Code 2.1.287 or later loads at a chat's start.
// It performs the ops crosschat's own MCP child sends this session in band (interrupt, rename, retune, stop, command),
// each through Claude Code's own nouns, and answers each in the file the op names. Every other delivery passes
// on untouched, so with no op pending it changes nothing but the two marker files it writes at session start.
//
//   - opParse: an op frame, or undefined for any other delivery.
//   - opCommands: the slash commands an op runs.
//   - defaultsPick, defaultsRestored: the home's defaults a retune must leave as they were (/model and /effort
//     save theirs as the home's default for new sessions; a retune changes this chat alone).
//   - toolOffer: crosschat's tools are the main chat's; no sub-agent sees or calls one.
//   - register: the wiring; the hooks below hand $ to top-level functions only.

/** Opens an op frame; the Go side (internal/engine/claude.go) writes the same prefix. */
export const OP_PREFIX = 'crosschat-op ';
/** How long an answer waits for a slash command still queued behind a running turn: past it the op is answered as queued. */
export const QUEUED_MS = 3000;
const KINDS = ['interrupt', 'rename', 'retune', 'stop', 'command'];
/** The answer file: an absolute path under crosschat's state, named by 32 hex digits. */
const ACK = /^\/.*\/claude-module\/[0-9a-f]{32}$/;

/** opParse reads a delivery's text as an op: the prefix and one JSON object on one line, of a known kind. */
export function opParse(text) {
  if (typeof text !== 'string' || !text.startsWith(OP_PREFIX) || text.includes('\n')) return undefined;
  let op;
  try { op = JSON.parse(text.slice(OP_PREFIX.length)); } catch { return undefined; }
  if (op === null || typeof op !== 'object' || !KINDS.includes(op.kind) || typeof op.arg !== 'string' || typeof op.ack !== 'string' || !ACK.test(op.ack) || op.ack.includes('/../')) return undefined;
  return { kind: op.kind, arg: op.arg, ack: op.ack };
}

/** opCommands is the slash commands rename, retune, stop and command run; an argument they cannot take throws. */
export function opCommands(op) {
  switch (op.kind) {
    case 'rename':
      if (op.arg.trim() === '') throw new Error('rename: no name');
      return [{ command: 'rename', args: op.arg }];
    case 'retune': {
      const tune = JSON.parse(op.arg);
      const out = [];
      if (typeof tune.model === 'string' && tune.model !== '') out.push({ command: 'model', args: tune.model });
      if (typeof tune.effort === 'string' && tune.effort !== '') out.push({ command: 'effort', args: tune.effort });
      if (out.length === 0) throw new Error('retune: no model or effort');
      return out;
    }
    case 'stop':
      return [{ command: 'exit' }];
    case 'command': {
      const typed = /^\/(\S+)(?:\s+([\s\S]*))?$/.exec(op.arg.trim());
      if (typed === null) throw new Error(`command: ${JSON.stringify(op.arg)} is no slash command`);
      return [typed[2] ? { command: typed[1], args: typed[2] } : { command: typed[1] }];
    }
  }
  return [];
}

/** The top-level settings a retune puts back; modelSettings, the per-model ones, is put back entry by entry. */
const DEFAULT_KEYS = ['effortLevel', 'model'];

const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
const copy = (v) => (v === undefined ? undefined : JSON.parse(JSON.stringify(v)));
const isMap = (v) => v !== null && typeof v === 'object' && !Array.isArray(v);

/** defaultsPick is what a settings object holds of the defaults a retune can change, absent keys left out. */
export function defaultsPick(settings) {
  const out = {};
  for (const k of [...DEFAULT_KEYS, 'modelSettings']) if (Object.hasOwn(settings, k)) out[k] = copy(settings[k]);
  return out;
}

/**
 * defaultsRestored is the settings object after, with every default before (defaultsPick) put back: a key or a
 * modelSettings entry absent before is removed. Undefined when after already holds them, so nothing is written.
 */
export function defaultsRestored(before, after) {
  const next = copy(after);
  let changed = false;
  const put = (into, key, from) => {
    changed = true;
    if (Object.hasOwn(from, key)) into[key] = copy(from[key]); else delete into[key];
  };
  const whole = !isMap(before.modelSettings ?? {}) || !isMap(after.modelSettings ?? {});
  for (const k of whole ? [...DEFAULT_KEYS, 'modelSettings'] : DEFAULT_KEYS) if (!same(before[k], after[k])) put(next, k, before);
  if (!whole) {
    const was = before.modelSettings ?? {};
    const now = after.modelSettings ?? {};
    for (const id of new Set([...Object.keys(was), ...Object.keys(now)])) {
      if (same(was[id], now[id])) continue;
      next.modelSettings ??= {};
      put(next.modelSettings, id, was);
    }
    if (changed && !Object.hasOwn(before, 'modelSettings') && isMap(next.modelSettings) && Object.keys(next.modelSettings).length === 0) delete next.modelSettings;
  }
  return changed ? next : undefined;
}

function message(error) {
  return error instanceof Error ? error.message : String(error);
}

/** The main loop's running turn, from turn.start to turn.complete: what an interrupt aborts. */
let turn;

async function answer($, op, error) {
  try { await $.fs.write(op.ack, JSON.stringify({ error })); }
  catch (e) { $.ui.log(`crosschat: answering op ${op.kind}: ${message(e)}`); }
}

/** runAll runs the slash commands in turn, resolving once they ran (a queued one after the running turn): "" or the first failure. */
async function runAll($, commands) {
  for (const c of commands) {
    try { await $.command.run(c); } catch (e) { return `/${c.command}: ${message(e)}`; }
  }
  return '';
}

/** The user settings file of this Claude Code home: where /model and /effort save the home's defaults. */
async function settingsFile($) {
  const dir = (await $.env.get('CLAUDE_CONFIG_DIR')) || `${await $.env.get('HOME')}/.claude`;
  const path = `${dir}/settings.json`;
  // a link (one settings file shared by several homes) is written where it leads: $.fs.write follows none
  const stat = await $.fs.stat(path, { resolve: true }).catch((e) => {
    if (/ENOENT$/.test(message(e))) return undefined;
    throw e;
  });
  return stat?.realPath ?? path;
}

/** settingsRead is the settings file's object, version and whether it exists: {} at version 0 when it is absent. */
async function settingsRead($, path) {
  const stat = await $.fs.stat(path).catch((e) => {
    if (/ENOENT$/.test(message(e))) return undefined;
    throw e;
  });
  if (stat === undefined) return { settings: {}, version: 0, exists: false };
  let settings;
  try { settings = JSON.parse(await $.fs.read(path)); } catch (e) { throw new Error(`reading ${path}: ${message(e)}`); }
  if (!isMap(settings)) throw new Error(`${path} holds no settings object`);
  return { settings, version: stat.version, exists: true };
}

/**
 * defaultsPut writes the defaults before back into the settings file, compare-and-set on the version it read so a
 * write landing in between is read again, never overwritten blind. A file the retune created (existed false) that
 * holds nothing once restored is removed, not left behind as {}.
 */
export async function defaultsPut($, path, before, existed) {
  for (let tries = 0; tries < 5; tries++) {
    const { settings, version, exists } = await settingsRead($, path);
    const next = defaultsRestored(before, settings);
    if (next === undefined) return;
    if (!existed && exists && Object.keys(next).length === 0) {
      // shortcut: $.fs.remove takes no ifVersion, so a write landing between the read and the remove is lost; the
      // window is one call wide on a file that held nothing but the retune's own keys
      await $.fs.remove(path);
      return;
    }
    const { isSet } = await $.fs.write(path, `${JSON.stringify(next, null, 2)}\n`, { ifVersion: version });
    if (isSet) return;
  }
  throw new Error(`${path} kept changing`);
}

async function perform($, op) {
  try {
    if (op.kind === 'interrupt') {
      if (turn === undefined) return answer($, op, 'interrupt: no running turn');
      await $.turn.abort({ turnId: turn });
      return answer($, op, '');
    }
    const commands = opCommands(op);
    if (commands[0]?.command === 'exit' || commands[0]?.command === 'quit') {
      await answer($, op, ''); // /exit ends this process: answer first
      $.command.run(commands[0]).catch((e) => $.ui.log(`crosschat: /exit: ${message(e)}`));
      return;
    }
    let restore = async () => '';
    if (op.kind === 'retune') {
      const path = await settingsFile($);
      const { settings, exists } = await settingsRead($, path);
      const before = defaultsPick(settings);
      restore = () => defaultsPut($, path, before, exists).then(() => '', (e) => `putting back the home's defaults in ${path}: ${message(e)}`);
    }
    const ran = runAll($, commands).then(async (why) => {
      const put = await restore();
      if (put !== '') $.ui.log(`crosschat: op ${op.kind}: ${put}`);
      return why || put;
    });
    // past QUEUED_MS a command still queued behind the running turn counts as done; the defaults go back once it ran
    return answer($, op, await Promise.race([ran, $.clock.sleep(QUEUED_MS).then(() => '')]));
  } catch (e) {
    return answer($, op, message(e));
  }
}

/** stateDir is crosschat's state directory, found as the Go side's paths.StateDir finds it. */
async function stateDir($) {
  const own = await $.env.get('CROSSCHAT_STATE');
  if (own) return own;
  const xdg = await $.env.get('XDG_STATE_HOME');
  if (xdg) return `${xdg}/crosschat`;
  const home = await $.env.get('HOME');
  if (home) return `${home}/.local/state/crosschat`;
  throw new Error('HOME is unset and neither CROSSCHAT_STATE nor XDG_STATE_HOME is set');
}

/**
 * sessionStart marks this process as running the module: the marker the Go side reads
 * (internal/engine/claude.go claudeModuleMarker, claudeCommands), named by this process's messaging socket.
 */
async function sessionStart($, e, next) {
  try {
    const socket = await $.env.get('CLAUDE_CODE_MESSAGING_SOCKET');
    // command- tells the Go side this module takes op command, which an older one passes on to the model
    if (socket) for (const mark of ['socket', 'command']) {
      try {
        await $.fs.write(`${await stateDir($)}/claude-module/${mark}-${socket.slice(socket.lastIndexOf('/') + 1)}`, socket);
      } catch (err) { $.ui.log(`crosschat: marking the module loaded (${mark}): ${message(err)}`); }
    }
  } catch (err) { $.ui.log(`crosschat: marking the module loaded: ${message(err)}`); }
  return next(e);
}

async function turnStart($, e, next) {
  if (e.agentId === undefined) turn = e.turnId;
  return next(e);
}

async function turnComplete($, e, next) {
  if (e.agentId === undefined && e.turnId === turn) turn = undefined;
  return next(e);
}

async function sessionReceive($, e, next) {
  const op = e.agentId === undefined ? opParse(e.text) : undefined;
  if (op === undefined) return next(e);
  perform($, op).catch((err) => $.ui.log(`crosschat: op ${op.kind}: ${message(err)}`));
  return { consumed: `crosschat op ${op.kind}` };
}

/** The names crosschat's tools have in Claude Code, by the plugin or by an entry in an MCP configuration. */
const OWN_TOOL = /^mcp__(plugin_crosschat_)?crosschat__/;

/** toolOffer keeps crosschat's tools, their list and their calls, from every sub-agent. */
async function toolOffer($, e, next) {
  return e.agentId !== undefined && OWN_TOOL.test(e.tool) ? { isOffered: false } : next(e);
}

export const register = (on) => {
  on('tool.offer', toolOffer);
  on('session.start', sessionStart);
  on('turn.start', turnStart);
  on('turn.complete', turnComplete);
  on('session.receive', sessionReceive);
};
