// Tests the pure parts of the Claude Code function-hook module: which
// deliveries are ops, and the slash commands each op runs.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { opParse, opCommands, defaultsPick, defaultsRestored, defaultsPut, register } from '../plugins/crosschat/hooks/claude-module.mjs';

const ack = '/s/crosschat/claude-module/0123456789abcdef0123456789abcdef';
const frame = (op) => 'crosschat-op ' + JSON.stringify(op);

test('opParse takes only a well-formed op frame', () => {
  const rows = [
    ['op frame', frame({ kind: 'rename', arg: 'x', ack }), { kind: 'rename', arg: 'x', ack }],
    ['ordinary prompt', 'hello there', undefined],
    ['prompt quoting the prefix mid-text', 'say crosschat-op {}', undefined],
    ['not a string', { kind: 'stop' }, undefined],
    ['two lines', frame({ kind: 'stop', arg: '', ack }) + '\nmore', undefined],
    ['bad JSON', 'crosschat-op {kind', undefined],
    ['unknown kind', frame({ kind: 'select', arg: '', ack }), undefined],
    ['arg not a string', frame({ kind: 'rename', arg: 3, ack }), undefined],
    ['ack outside claude-module', frame({ kind: 'stop', arg: '', ack: '/etc/0123456789abcdef0123456789abcdef' }), undefined],
    ['ack climbing out', frame({ kind: 'stop', arg: '', ack: '/s/../claude-module/0123456789abcdef0123456789abcdef' }), undefined],
    ['ack relative', frame({ kind: 'stop', arg: '', ack: 'claude-module/0123456789abcdef0123456789abcdef' }), undefined],
    ['ack nonce short', frame({ kind: 'stop', arg: '', ack: '/s/claude-module/0123' }), undefined],
  ];
  for (const [name, text, want] of rows) assert.deepEqual(opParse(text), want, name);
});

test('opCommands maps each op to its slash commands', () => {
  const rows = [
    ['rename', { kind: 'rename', arg: 'my chat' }, [{ command: 'rename', args: 'my chat' }]],
    ['retune both', { kind: 'retune', arg: '{"model":"opus","effort":"high"}' }, [{ command: 'model', args: 'opus' }, { command: 'effort', args: 'high' }]],
    ['retune effort only', { kind: 'retune', arg: '{"effort":"low"}' }, [{ command: 'effort', args: 'low' }]],
    ['stop', { kind: 'stop', arg: '' }, [{ command: 'exit' }]],
    ['a command', { kind: 'command', arg: '/compact' }, [{ command: 'compact' }]],
    ['a command with arguments', { kind: 'command', arg: ' /plug:go keep\nthe plan ' }, [{ command: 'plug:go', args: 'keep\nthe plan' }]],
    ['interrupt runs no command', { kind: 'interrupt', arg: '' }, []],
  ];
  for (const [name, op, want] of rows) assert.deepEqual(opCommands(op), want, name);
  assert.throws(() => opCommands({ kind: 'rename', arg: '  ' }), { message: 'rename: no name' });
  assert.throws(() => opCommands({ kind: 'retune', arg: '{}' }), { message: 'retune: no model or effort' });
  assert.throws(() => opCommands({ kind: 'command', arg: 'compact' }), { message: 'command: "compact" is no slash command' });
});

test('defaultsRestored puts back the home defaults a retune changed, and nothing else', () => {
  const rows = [
    ['effortLevel present before, changed', { effortLevel: 'low', theme: 'dark' }, { effortLevel: 'high', theme: 'light' }, { effortLevel: 'low', theme: 'light' }],
    ['effortLevel absent before, added', { theme: 'dark' }, { theme: 'dark', effortLevel: 'low' }, { theme: 'dark' }],
    ['model present before, changed', { model: 'opus' }, { model: 'haiku' }, { model: 'opus' }],
    ['model entry present before, changed; other entries kept',
      { modelSettings: { 'claude-haiku-5-5': { effortLevel: 'high' }, 'claude-opus-5-5': { effortLevel: 'max' } } },
      { modelSettings: { 'claude-haiku-5-5': { effortLevel: 'low' }, 'claude-opus-5-5': { effortLevel: 'max' } } },
      { modelSettings: { 'claude-haiku-5-5': { effortLevel: 'high' }, 'claude-opus-5-5': { effortLevel: 'max' } } }],
    ['model entry absent before, added', { modelSettings: { 'claude-opus-5-5': { effortLevel: 'max' } } },
      { modelSettings: { 'claude-opus-5-5': { effortLevel: 'max' }, 'claude-haiku-5-5': { effortLevel: 'low' } } },
      { modelSettings: { 'claude-opus-5-5': { effortLevel: 'max' } } }],
    ['modelSettings absent before, added', { theme: 'dark' }, { theme: 'dark', modelSettings: { 'claude-haiku-5-5': { effortLevel: 'low' } } }, { theme: 'dark' }],
    ['modelSettings malformed after, put back whole', { modelSettings: { a: 1 } }, { modelSettings: 'x' }, { modelSettings: { a: 1 } }],
    ['nothing changed', { effortLevel: 'low', modelSettings: { a: 1 } }, { effortLevel: 'low', modelSettings: { a: 1 }, theme: 'light' }, undefined],
  ];
  for (const [name, before, after, want] of rows) {
    const was = JSON.stringify(after);
    assert.deepEqual(defaultsRestored(defaultsPick(before), after), want, name);
    assert.equal(JSON.stringify(after), was, `${name}: after left as it was`);
  }
});

test('defaultsPut removes a settings file the retune created, and writes back one that was there', async () => {
  // fs is a one-file fake of the function-hooks $.fs: text undefined is no file
  const fakeFs = (text) => {
    const file = { text, version: 1, calls: [] };
    file.fs = {
      stat: async () => { if (file.text === undefined) throw new Error('stat: ENOENT'); return { version: file.version }; },
      read: async () => file.text,
      write: async (path, t, { ifVersion }) => { file.calls.push(`write ${t.trim()}`); if (ifVersion !== file.version) return { isSet: false }; file.text = t; file.version++; return { isSet: true }; },
      remove: async () => { file.calls.push('remove'); file.text = undefined; },
    };
    return file;
  };
  const rows = [
    ['absent before, created by /model', undefined, false, '{"model":"haiku"}', ['remove'], undefined],
    ['present and empty before, /model added a key', '{}', true, '{"model":"haiku"}', ['write {}'], '{}\n'],
    ['absent before, the person added another key since', undefined, false, '{"model":"haiku","theme":"dark"}', ['write {\n  "theme": "dark"\n}'], '{\n  "theme": "dark"\n}\n'],
  ];
  for (const [name, beforeText, existed, afterText, wantCalls, wantText] of rows) {
    const f = fakeFs(afterText);
    await defaultsPut({ fs: f.fs }, '/cfg/settings.json', defaultsPick(beforeText === undefined ? {} : JSON.parse(beforeText)), existed);
    assert.deepEqual(f.calls, wantCalls, name);
    assert.equal(f.text, wantText, name);
  }
});

test('a mark that cannot be written leaves the other one written', async () => {
  const handlers = {};
  register((event, handler) => { handlers[event] = handler; });
  const wrote = [];
  const env = { CLAUDE_CODE_MESSAGING_SOCKET: '/t/x.sock', CROSSCHAT_STATE: '/s' };
  const $ = {
    env: { get: async (name) => env[name] },
    fs: { write: async (path) => { if (path.includes('socket-')) throw new Error('read only'); wrote.push(path); } },
    ui: { log() {} },
  };
  await handlers['session.start']($, {}, (e) => e);
  assert.deepEqual(wrote, ['/s/claude-module/command-x.sock']);
});

test("a sub-agent is offered none of crosschat's tools, and nothing else changes", async () => {
  const handlers = {};
  register((event, handler) => { handlers[event] = handler; });
  const shown = { isOffered: true };
  for (const [e, want] of [
    [{ tool: 'mcp__plugin_crosschat_crosschat__chats', for: 'list', agentId: 'a1' }, { isOffered: false }],
    [{ tool: 'mcp__crosschat__message', for: 'call', agentId: 'a1' }, { isOffered: false }],
    [{ tool: 'mcp__plugin_crosschat_crosschat__chats', for: 'list' }, shown],
    [{ tool: 'mcp__harvester__read', for: 'list', agentId: 'a1' }, shown],
    [{ tool: 'Bash', for: 'list', agentId: 'a1' }, shown],
  ]) assert.deepEqual(await handlers['tool.offer']({}, e, async () => shown), want, JSON.stringify(e));
});
