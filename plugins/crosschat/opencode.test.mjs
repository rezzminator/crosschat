import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";

const FIXTURES = fileURLToPath(new URL("../../internal/capture/testdata/opencode/", import.meta.url));
const fixture = (name) => JSON.parse(fs.readFileSync(path.join(FIXTURES, name), "utf8"));
const SID = "ses_d675f771affeo06NNe1Y2MB2V1";

const SPECS = [
  { name: "ls", description: "List chats.", input_schema: { type: "object", properties: { all: { type: "boolean", description: "Also ended." }, engine: { type: "string", enum: ["claude", "codex", "opencode"] } } } },
  { name: "call", description: "Send a message.", input_schema: { type: "object", properties: { to: { type: "string", description: "Receiver." }, wait: { type: "integer", minimum: 0, maximum: 600 } }, required: ["to"] } },
  { name: "new", description: "Start a chat.", input_schema: { type: "object", properties: { argv: { type: "array", items: { type: "string" }, minItems: 1, description: "Engine arguments." }, env: { type: "object", additionalProperties: { type: "string" } } } } },
  { name: "whoami", description: "Who am I.", input_schema: { type: "object", properties: {} } },
];

// The stand-in for the crosschat binary, reached through the real launcher by CROSSCHAT_BIN.
const FAKE_BIN = `#!/usr/bin/env node
const fs = require("node:fs");
const argv = process.argv.slice(2);
const log = (o) => fs.appendFileSync(process.env.FAKE_LOG, JSON.stringify(o) + "\\n");
let buf = "";
process.stdin.on("data", (d) => {
  buf += d;
  if (argv[0] === "watch") {
    let i;
    while ((i = buf.indexOf("\\n")) >= 0) {
      const line = JSON.parse(buf.slice(0, i));
      buf = buf.slice(i + 1);
      log({ argv, line });
      if (line.op === "prompt" && line.text === "trigger") process.stdout.write(JSON.stringify({ op: "inject", id: 7, session: line.session, text: "mail" }) + "\\n");
      if (line.op === "prompt" && line.text === "trigger-fail") process.stdout.write(JSON.stringify({ op: "inject", id: 8, session: line.session, text: "boom" }) + "\\n");
      if (line.op === "prompt" && line.text.startsWith("emit:")) process.stdout.write(line.text.slice(5) + "\\n");
      if (line.op === "prompt" && line.text === "trigger-refused") process.stdout.write(JSON.stringify({ op: "inject", id: 9, session: line.session, text: "refused" }) + "\\n");
    }
  }
});
process.stdin.on("end", () => {
  if (argv[0] === "watch") log({ argv, closed: true });
  if (argv[0] === "tool" && argv[1] === "--list") process.stdout.write(process.env.FAKE_SPECS);
  else if (argv[0] === "tool" && argv[1] === "whoami") {
    process.stdout.write("crosschat: no chat recorded for this session\\n");
    process.exitCode = 1;
  } else if (argv[0] === "tool") process.stdout.write("ran " + argv.slice(1).join(" ") + " stdin=" + buf + "\\n");
});
`;

const FAKE_ZOD = `
const mk = (type, o = {}) => ({ type, ...o,
  describe: (desc) => mk(type, { ...o, desc }), optional: () => mk(type, { ...o, opt: true }),
  int: () => mk(type, { ...o, isInt: true }), min: (lo) => mk(type, { ...o, lo }), max: (hi) => mk(type, { ...o, hi }) });
exports.z = { string: () => mk("string"), boolean: () => mk("boolean"), number: () => mk("number"), enum: (values) => mk("enum", { values }),
  array: (item) => mk("array", { item }), record: (key, value) => mk("record", { key, value }) };
`;

let dir, logFile, plugin;
before(async () => {
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "crosschat-oc-"));
  logFile = path.join(dir, "fake.jsonl");
  fs.writeFileSync(path.join(dir, "fake-crosschat"), FAKE_BIN, { mode: 0o755 });
  fs.mkdirSync(path.join(dir, "config", "node_modules", "zod"), { recursive: true });
  fs.writeFileSync(path.join(dir, "config", "node_modules", "zod", "package.json"), '{"name":"zod","main":"index.js"}');
  fs.writeFileSync(path.join(dir, "config", "node_modules", "zod", "index.js"), FAKE_ZOD);
  // A run from inside a chat carries that chat's identity: a test sets what it needs.
  for (const name of ["CROSSCHAT_CHAT", "CROSSCHAT_ENV", "CROSSCHAT_SESSION", "CROSSCHAT_OFF"]) delete process.env[name];
  Object.assign(process.env, { CROSSCHAT_BIN: path.join(dir, "fake-crosschat"), FAKE_LOG: logFile, FAKE_SPECS: JSON.stringify(SPECS), OPENCODE_CONFIG_DIR: path.join(dir, "config"), CROSSCHAT_STATE: path.join(dir, "state"), PLUGIN_LOG_DIR: path.join(dir, "logs") });
  ({ CrosschatPlugin: plugin } = await import("./opencode.js"));
});
const loaded = [];
const load = async (input) => {
  const hooks = await plugin(input);
  loaded.push(hooks);
  return hooks;
};
after(async () => {
  for (const h of loaded) await h.dispose?.();
  fs.rmSync(dir, { recursive: true, force: true });
});

const fakeLines = () => (fs.existsSync(logFile) ? fs.readFileSync(logFile, "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l)) : []);
const watchLines = () => fakeLines().filter((l) => l.line).map((l) => l.line);
async function waitFor(what, cond) {
  const deadline = Date.now() + 5000;
  while (Date.now() < deadline) {
    const v = cond();
    if (v) return v;
    await new Promise((r) => setTimeout(r, 20));
  }
  assert.fail(`timed out waiting for ${what}; fake binary saw ${JSON.stringify(fakeLines())}`);
}
const reset = () => fs.rmSync(logFile, { force: true });

function fakeClient(over = {}) {
  const calls = { promptAsync: [], messages: [], abort: [], update: [], publish: [], create: [] };
  return {
    calls,
    tui: { publish: async (a) => void calls.publish.push(a) },
    session: {
      create: async (a) => (calls.create.push(a), { data: { id: SID } }),
      abort: async (a) => void calls.abort.push(a),
      update: async (a) => void calls.update.push(a),
      promptAsync: over.promptAsync || (async (a) => void calls.promptAsync.push(a)),
      messages: async (a) => {
        calls.messages.push(a);
        return { data: over.messages || [] };
      },
    },
  };
}

const messages = [
  { info: { role: "user" }, parts: [{ type: "text", text: "say hi" }] },
  { info: { role: "assistant", finish: "tool-calls", time: { completed: 1 } }, parts: [{ type: "text", text: "working" }] },
  { info: { role: "assistant", finish: "stop", time: { completed: 2 } }, parts: [{ type: "reasoning", text: "hmm" }, { type: "text", text: "hi " }, { type: "text", text: "there" }] },
];

test("session events and the prompt hook become the lines of the protocol", async () => {
  reset();
  const client = fakeClient({ messages });
  const hooks = await load({ client });
  const created = fixture("session.created.json");
  const updated = fixture("session.updated.json");
  const chat = fixture("chat.message.json");
  await hooks.event({ event: created });
  await hooks.event({ event: { type: "session.created", properties: { info: { id: "ses_child", parentID: SID, directory: "/work/demo", title: "sub" } } } });
  await hooks["chat.message"]({ sessionID: "ses_child", model: chat.inp.model }, { parts: [{ type: "text", text: "sub task" }] });
  await hooks["chat.message"](chat.inp, { parts: [{ type: "text", text: "say" }, { type: "text", text: "hi" }] });
  await hooks.event({ event: fixture("session.idle.json") });
  await hooks.event({ event: updated }); // same title as at creation: no line
  updated.properties.info.title = "Greeting";
  await hooks.event({ event: updated });
  updated.properties.info.title = "Mine"; // a title over a real one is a person's
  await hooks.event({ event: updated });
  await hooks.event({ event: { type: "session.deleted", properties: { info: { id: SID } } } });
  await hooks.dispose();
  await waitFor("watch closed", () => fakeLines().some((l) => l.closed));
  assert.deepEqual(watchLines(), [
    { op: "start", session: SID, directory: "/work/demo", title: "New session - 2026-12-21T12:43:07.365Z" },
    { op: "prompt", session: SID, text: "say\nhi", model: "opencode/deepseek-v4.1-flash-free" },
    { op: "stop", session: SID, answer: "hi there" },
    { op: "title", session: SID, title: "Greeting" },
    { op: "title", session: SID, title: "Mine", renamed: true },
    { op: "end", session: SID, reason: "deleted" },
  ]);
  assert.deepEqual(client.calls.messages, [{ path: { id: SID } }]);
  assert.deepEqual(fakeLines()[0].argv, ["watch", "--engine", "opencode", "--host-pid", String(process.pid)]);
});

test("a title set before the first prompt is a person's", async () => {
  reset();
  const hooks = await load({ client: fakeClient({ messages }) });
  const updated = fixture("session.updated.json");
  await hooks.event({ event: fixture("session.created.json") });
  updated.properties.info.title = "Mine";
  await hooks.event({ event: updated });
  await hooks.dispose();
  await waitFor("watch closed", () => fakeLines().some((l) => l.closed));
  assert.deepEqual(watchLines().at(-1), { op: "title", session: SID, title: "Mine", renamed: true });
});

test("OpenCode's own title landing after crosschat named the session is no person's", async () => {
  reset();
  const hooks = await load({ client: fakeClient({ messages }) });
  const updated = fixture("session.updated.json");
  const chat = fixture("chat.message.json");
  await hooks.event({ event: fixture("session.created.json") });
  await hooks["chat.message"](chat.inp, { parts: [{ type: "text", text: "hi" }] });
  await emit(hooks, { op: "do", id: 1, kind: "rename", arg: "Plan" });
  await waitFor("ack of the rename", () => acks().length === 1);
  for (const title of ["Plan", "Greeting", "Mine"]) {
    updated.properties.info.title = title;
    await hooks.event({ event: updated });
  }
  await hooks.dispose();
  await waitFor("watch closed", () => fakeLines().some((l) => l.closed));
  assert.deepEqual(watchLines().filter((l) => l.op === "title"), [
    { op: "title", session: SID, title: "Plan" },
    { op: "title", session: SID, title: "Greeting" },
    { op: "title", session: SID, title: "Mine", renamed: true },
  ]);
});

test("a session created with no title still has its later titles sent", async () => {
  reset();
  const hooks = await load({ client: fakeClient({ messages }) });
  const created = fixture("session.created.json");
  delete created.properties.info.title;
  const updated = fixture("session.updated.json");
  const chat = fixture("chat.message.json");
  await hooks.event({ event: created });
  await hooks["chat.message"](chat.inp, { parts: [{ type: "text", text: "hi" }] });
  updated.properties.info.title = "Greeting";
  await hooks.event({ event: updated });
  await hooks.dispose();
  await waitFor("watch closed", () => fakeLines().some((l) => l.closed));
  assert.deepEqual(watchLines().at(-1), { op: "title", session: SID, title: "Greeting" });
});

test("an inject line is answered by promptAsync and an ack, a refused one by a failed ack", async () => {
  reset();
  const client = fakeClient({
    promptAsync: async (a) => {
      if (a.body.parts[0].text === "boom") throw new Error("session busy");
      if (a.body.parts[0].text === "refused") return { error: { name: "NotFoundError" } };
      return { data: true };
    },
  });
  const hooks = await load({ client });
  const chat = fixture("chat.message.json");
  await hooks["chat.message"](chat.inp, { parts: [{ type: "text", text: "trigger" }] });
  await hooks["chat.message"](chat.inp, { parts: [{ type: "text", text: "trigger-fail" }] });
  await hooks["chat.message"](chat.inp, { parts: [{ type: "text", text: "trigger-refused" }] });
  await waitFor("three acks", () => watchLines().filter((l) => l.op === "ack").length === 3);
  assert.deepEqual(watchLines().filter((l) => l.op === "ack"), [
    { op: "ack", id: 7, ok: true },
    { op: "ack", id: 8, ok: false, error: "session busy" },
    { op: "ack", id: 9, ok: false, error: '{"name":"NotFoundError"}' },
  ]);
  await hooks.dispose();
});

test("the tools come from tool --list and run the tool entry with the caller", async () => {
  reset();
  const hooks = await load({ client: fakeClient() });
  assert.deepEqual(Object.keys(hooks.tool), ["crosschat_ls", "crosschat_call", "crosschat_new", "crosschat_whoami"]);
  assert.equal(hooks.tool.crosschat_call.description, "Send a message.");
  const { args } = hooks.tool.crosschat_call;
  assert.equal(args.to.type, "string");
  assert.equal(args.to.desc, "Receiver.");
  assert.equal(args.to.opt, undefined);
  assert.deepEqual(hooks.tool.crosschat_ls.args.engine.values, ["claude", "codex", "opencode"]);
  assert.equal(hooks.tool.crosschat_ls.args.all.opt, true);
  await hooks.event({ event: fixture("session.created.json") });
  const out = await hooks.tool.crosschat_call.execute({ to: "a", message: "m" }, { sessionID: SID });
  assert.equal(out, `ran call --engine opencode --caller ${SID} stdin={"to":"a","message":"m"}`);
  await assert.rejects(hooks.tool.crosschat_whoami.execute({}, { sessionID: SID }), { message: "crosschat: no chat recorded for this session" });
  await hooks.dispose();
});

test("a sub-agent's session gets no tool, one made before this process included", async () => {
  reset();
  const client = fakeClient();
  const parents = { ses_before: SID, ses_person: undefined };
  client.session.get = async ({ path: { id } }) => (id in parents ? { data: { id, parentID: parents[id] } } : { error: "not found" });
  const hooks = await load({ client });
  await hooks.event({ event: { type: "session.created", properties: { info: { id: "ses_child", parentID: SID, directory: "/work/demo", title: "sub" } } } });
  const off = Object.fromEntries(Object.keys(hooks.tool).map((name) => [name, false]));
  for (const [sessionID, want] of [["ses_child", { bash: true, ...off }], ["ses_before", { bash: true, ...off }], ["ses_person", { bash: true }], ["ses_unknown", { bash: true, ...off }]]) {
    const message = { tools: { bash: true } };
    await hooks["chat.message"]({ sessionID }, { message, parts: [{ type: "text", text: "go" }] });
    assert.deepEqual(message.tools, want, sessionID);
  }
  for (const sessionID of ["ses_child", "ses_before"]) await assert.rejects(hooks.tool.crosschat_ls.execute({}, { sessionID }), /main chats only/);
  await hooks.dispose();
});

test("a session an older OpenCode created keeps the plugin on", async () => {
  reset();
  const hooks = await load({ client: fakeClient() });
  const created = fixture("session.created.json");
  created.properties.info.version = "0.15.2";
  await hooks.event({ event: created });
  await waitFor("the start line", () => watchLines().some((l) => l.op === "start"));
  await hooks.dispose();
});

test("a session reporting OpenCode 2.x turns the plugin off and closes the child", async () => {
  reset();
  const hooks = await load({ client: fakeClient() });
  const created = fixture("session.created.json");
  created.properties.info.version = "2.0.1";
  await hooks.event({ event: created });
  await hooks["chat.message"](fixture("chat.message.json").inp, { parts: [{ type: "text", text: "x" }] });
  await waitFor("watch closed", () => fakeLines().some((l) => l.closed));
  assert.deepEqual(watchLines(), []);
  const rows = fs.readFileSync(path.join(dir, "logs", "crosschat", "errors.jsonl"), "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l));
  const row = rows.find((r) => r.msg === "OpenCode version outside >=1.0.0 <2.0.0: crosschat stays off");
  assert.ok(row, `no version row in ${JSON.stringify(rows)}`);
  assert.deepEqual(Object.keys(row), ["ts", "plugin", "version", "level", "event", "msg", "where", "detail"]);
  assert.deepEqual([row.plugin, row.version, row.level, row.event, row.detail.version], ["crosschat", "0.1.0", "error", "opencode-plugin", "2.0.1"]);
});

test("a client without promptAsync leaves the plugin off", async () => {
  reset();
  assert.deepEqual(await load({ client: { session: {} } }), {});
  assert.deepEqual(fakeLines(), []);
});

const emit = (hooks, line) => hooks["chat.message"](fixture("chat.message.json").inp, { parts: [{ type: "text", text: "emit:" + JSON.stringify({ session: SID, ...line }) }] });
const acks = () => watchLines().filter((l) => l.op === "ack").sort((a, b) => a.id - b.id); // lines are answered concurrently

test("an inject line carries the chat's model and variant, is sent once more untuned when the server refuses that, and never after a thrown failure", async () => {
  reset();
  const client = fakeClient({
    promptAsync: async (a) => {
      client.calls.promptAsync.push(a);
      if (a.body.model?.modelID === "bad") return { error: "unknown model" };
      if (a.body.model?.modelID === "lost") throw new Error("socket hang up");
    },
  });
  const hooks = await load({ client });
  await emit(hooks, { op: "inject", id: 1, text: "mail", model: "anthropic/claude-x", variant: "high" });
  await emit(hooks, { op: "inject", id: 2, text: "mail2", model: "p/bad", variant: "low" });
  await emit(hooks, { op: "inject", id: 3, text: "mail3" });
  await emit(hooks, { op: "inject", id: 4, text: "mail4", model: "p/lost" });
  await waitFor("four acks", () => acks().length === 4);
  // the lines are handled concurrently: compare by text, the tuned try before its untuned retry
  const sent = client.calls.promptAsync.map((a) => a.body).sort((x, y) => (x.parts[0].text + (x.model ? "~" : "")).localeCompare(y.parts[0].text + (y.model ? "~" : "")));
  assert.deepEqual(sent, [
    { parts: [{ type: "text", text: "mail" }], model: { providerID: "anthropic", modelID: "claude-x" }, variant: "high" },
    { parts: [{ type: "text", text: "mail2" }] },
    { parts: [{ type: "text", text: "mail2" }], model: { providerID: "p", modelID: "bad" }, variant: "low" },
    { parts: [{ type: "text", text: "mail3" }] },
    { parts: [{ type: "text", text: "mail4" }], model: { providerID: "p", modelID: "lost" } },
  ]);
  assert.deepEqual(acks(), [{ op: "ack", id: 1, ok: true }, { op: "ack", id: 2, ok: true }, { op: "ack", id: 3, ok: true }, { op: "ack", id: 4, ok: false, error: "socket hang up" }]);
  await hooks.dispose();
});

test("do lines run the client's own calls and are acked, interrupt aborts and acks once the session is idle", async () => {
  reset();
  const client = fakeClient();
  const hooks = await load({ client });
  // a session whose status never reached the plugin may be busy: it is aborted
  await emit(hooks, { op: "do", id: 0, kind: "interrupt" });
  await waitFor("ack of the interrupt of a session of unknown status", () => acks().length === 1);
  assert.deepEqual(client.calls.abort, [{ path: { id: SID } }]);
  client.calls.abort.length = 0;
  reset();
  await hooks.event({ event: { type: "session.status", properties: { sessionID: SID, status: { type: "idle" } } } });
  // an idle status may be the last turn's, older than the prompt that started this one: aborted too
  await emit(hooks, { op: "do", id: 1, kind: "interrupt" });
  await waitFor("ack of the interrupt of a session last seen idle", () => acks().length === 1);
  assert.deepEqual(client.calls.abort, [{ path: { id: SID } }]);
  client.calls.abort.length = 0;
  await hooks.event({ event: { type: "session.status", properties: { sessionID: SID, status: { type: "busy" } } } });
  await emit(hooks, { op: "do", id: 2, kind: "interrupt" });
  await waitFor("abort", () => client.calls.abort.length === 1);
  assert.equal(acks().length, 1, "acked before the session went idle");
  await hooks.event({ event: { type: "session.idle", properties: { sessionID: SID } } });
  await waitFor("ack of the interrupt", () => acks().length === 2);
  await emit(hooks, { op: "do", id: 3, kind: "rename", arg: "Plan" });
  await emit(hooks, { op: "do", id: 4, kind: "select" });
  await emit(hooks, { op: "do", id: 5, kind: "bogus" });
  await emit(hooks, { op: "do", id: 6, kind: "stop" });
  await waitFor("six acks", () => acks().length === 6);
  assert.deepEqual(acks(), [
    { op: "ack", id: 1, ok: true },
    { op: "ack", id: 2, ok: true },
    { op: "ack", id: 3, ok: true },
    { op: "ack", id: 4, ok: true },
    { op: "ack", id: 5, ok: false, error: 'unknown op kind "bogus"' },
    { op: "ack", id: 6, ok: true },
  ]);
  assert.deepEqual(client.calls.abort, [{ path: { id: SID } }]);
  assert.deepEqual(client.calls.update, [{ path: { id: SID }, body: { title: "Plan" } }]);
  await waitFor("app.exit", () => client.calls.publish.length === 2);
  assert.deepEqual(client.calls.publish, [
    { body: { type: "tui.session.select", properties: { sessionID: SID } } },
    { body: { type: "tui.command.execute", properties: { command: "app.exit" } } },
  ]);
  await hooks.dispose();
});

test("a command line runs as a session call when the server has one, and is refused as the screen's own otherwise", async () => {
  reset();
  const ran = [];
  const client = fakeClient({ messages: [{ info: { role: "assistant", providerID: "p", modelID: "m" } }, { info: { role: "user" } }] });
  client.command = { list: async () => ({ data: [{ name: "review" }, { name: "broken" }] }) };
  client.session.command = async (a) => (ran.push(a), a.body.command === "broken" ? { error: "no agent" } : {});
  client.session.summarize = async (a) => void ran.push(a);
  const hooks = await load({ client });
  for (const [id, arg] of ["/compact", "/review the pier\nand dock", "/new", "/broken", "review"].entries()) {
    await emit(hooks, { op: "do", id: id + 1, kind: "command", arg });
    await waitFor(`ack of ${arg}`, () => acks().length === id + 1);
  }
  assert.deepEqual(acks(), [
    { op: "ack", id: 1, ok: true },
    { op: "ack", id: 2, ok: true },
    { op: "ack", id: 3, ok: false, error: "/new is a command of the screen alone", no_route: true },
    { op: "ack", id: 4, ok: false, error: "no agent" },
    { op: "ack", id: 5, ok: false, error: '"review" is no slash command' },
  ]);
  assert.deepEqual(ran, [
    { path: { id: SID }, body: { providerID: "p", modelID: "m" } },
    { path: { id: SID }, body: { command: "review", arguments: "the pier\nand dock" } },
    { path: { id: SID }, body: { command: "broken", arguments: "" } },
  ]);
  await hooks.dispose();
});

test("a permission or question the session waits on is a waiting line, its answer the end of it, a sub-agent's none", async () => {
  reset();
  const hooks = await load({ client: fakeClient() });
  await hooks.event({ event: { type: "session.created", properties: { info: { id: "ses_child", parentID: SID, directory: "/w", title: "sub" } } } });
  for (const [type, sessionID] of [["permission.asked", SID], ["permission.replied", SID], ["question.asked", SID], ["question.rejected", SID], ["question.asked", "ses_child"], ["question.replied", SID]]) {
    await hooks.event({ event: { type, properties: { sessionID } } });
  }
  await waitFor("five waiting lines", () => watchLines().length === 5);
  await hooks.dispose();
  assert.deepEqual(watchLines(), [
    { op: "waiting", session: SID, for: "permission" },
    { op: "waiting", session: SID, for: "" },
    { op: "waiting", session: SID, for: "question" },
    { op: "waiting", session: SID, for: "" },
    { op: "waiting", session: SID, for: "" },
  ]);
});

test("the shell of a session knows it, the first lines of a crosschat-made process bind its chat once, CROSSCHAT_OFF stops it all", async () => {
  reset();
  process.env.CROSSCHAT_CHAT = "chat-1";
  const hooks = await load({ client: fakeClient() });
  delete process.env.CROSSCHAT_CHAT;
  await hooks.event({ event: { type: "session.created", properties: { info: { id: "ses_child", parentID: SID, directory: "/w", title: "sub" } } } });
  const env = {};
  await hooks["shell.env"]({ sessionID: SID }, { env });
  const childEnv = {};
  await hooks["shell.env"]({ sessionID: "ses_child" }, { env: childEnv });
  await hooks["shell.env"]({}, { env: childEnv });
  assert.deepEqual([env, childEnv], [{ CROSSCHAT_SESSION: SID }, {}]);
  await hooks.event({ event: fixture("session.created.json") });
  await hooks["chat.message"](fixture("chat.message.json").inp, { parts: [{ type: "text", text: "say" }] });
  await waitFor("start and prompt lines", () => watchLines().length === 2);
  await hooks.dispose();
  assert.deepEqual(watchLines().map((l) => [l.op, l.chat]), [["start", "chat-1"], ["prompt", undefined]]);
  reset();
  process.env.CROSSCHAT_OFF = "1";
  try {
    assert.deepEqual(await load({ client: fakeClient() }), {});
  } finally {
    delete process.env.CROSSCHAT_OFF;
  }
  assert.deepEqual(fakeLines(), []);
});

test("the config hook registers each commands/*.md as a crosschat-{name} command with its body as template", async () => {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "crosschat-oc-cmd-"));
  try {
    fs.mkdirSync(path.join(home, "commands"));
    fs.cpSync(fileURLToPath(new URL("./libexec", import.meta.url)), path.join(home, "libexec"), { recursive: true }); // a spawn that finds no launcher leaves its timeout running: 60 s more for this file
    fs.writeFileSync(path.join(home, "commands", "branch.md"), '---\ndescription: "Forks this chat."\nargument-hint: "[x]"\n---\n\n# Branch\n\nArguments: $ARGUMENTS\n\n"${CLAUDE_PLUGIN_ROOT}/libexec/crosschat" branch\n');
    fs.writeFileSync(path.join(home, "commands", "plain.md"), "no frontmatter\n");
    for (const file of ["opencode.js", "log.js", "tools.js"]) fs.copyFileSync(fileURLToPath(new URL(`./${file}`, import.meta.url)), path.join(home, file));
    const { CrosschatPlugin } = await import(path.join(home, "opencode.js"));
    const hooks = await CrosschatPlugin({ client: fakeClient() });
    const cfg = { command: { mine: { template: "keep" } } };
    await hooks.config(cfg);
    await hooks.dispose();
    assert.deepEqual(cfg.command, { "crosschat-branch": { template: `# Branch\n\nArguments: $ARGUMENTS\n\n"${path.join(fs.realpathSync(home), "libexec", "crosschat")}" branch`, description: "Forks this chat." }, mine: { template: "keep" } });
  } finally {
    fs.rmSync(home, { recursive: true, force: true });
  }
  // the commands this repository ships: every file becomes a command with a description and a template
  const shipped = fs.readdirSync(fileURLToPath(new URL("./commands/", import.meta.url))).filter((f) => f.endsWith(".md"));
  assert.notEqual(shipped.length, 0);
  const hooks = await load({ client: fakeClient() });
  const cfg = {};
  await hooks.config(cfg);
  assert.deepEqual(Object.keys(cfg.command).sort(), shipped.map((f) => "crosschat-" + f.slice(0, -3)).sort());
  for (const c of Object.values(cfg.command)) assert.ok(c.description && c.template.includes("$ARGUMENTS") && !c.template.includes("CLAUDE_PLUGIN_ROOT"), JSON.stringify(c));
  await hooks.dispose();
});

test("a process crosschat opened on a session starts it at once, one that forks it or no crosschat chat does not, and one with neither session nor prompt gets a session, shown", async () => {
  const argv = process.argv;
  let made;
  const none = [[], []];
  const startsFor = async (args, chat) => {
    reset();
    process.argv = [...argv, ...args];
    if (chat) process.env.CROSSCHAT_CHAT = chat;
    try {
      const client = fakeClient();
      const hooks = await load({ client });
      await hooks["chat.message"](fixture("chat.message.json").inp, { parts: [{ type: "text", text: "say" }] });
      await waitFor("the prompt line", () => watchLines().some((l) => l.op === "prompt"));
      made = [client.calls.create, client.calls.publish.slice(0, 1)];
      await hooks.dispose();
      return watchLines().map((l) => [l.op, l.session, l.chat]);
    } finally {
      process.argv = argv;
      delete process.env.CROSSCHAT_CHAT;
    }
  };
  assert.deepEqual(await startsFor(["-s", "ses_resumed"], "c1"), [["start", "ses_resumed", "c1"], ["prompt", SID, undefined]]);
  assert.deepEqual(await startsFor(["--session=ses_resumed"], "c1"), [["start", "ses_resumed", "c1"], ["prompt", SID, undefined]]);
  assert.deepEqual(await startsFor(["-s", "ses_resumed", "--fork"], "c1"), [["prompt", SID, "c1"]]);
  assert.deepEqual(made, none);
  assert.deepEqual(await startsFor(["-s", "ses_resumed"], ""), [["prompt", SID, undefined]]);
  assert.deepEqual(await startsFor(["--prompt=say run"], "c1"), [["prompt", SID, "c1"]]);
  assert.deepEqual(made, none);
  assert.deepEqual(await startsFor([], ""), [["prompt", SID, undefined]]);
  assert.deepEqual(made, none);
  assert.deepEqual(await startsFor(["-m", "p/m"], "c1"), [["prompt", SID, "c1"]]);
  assert.deepEqual(made, [[{ body: {} }], [{ body: { type: "tui.session.select", properties: { sessionID: SID } } }]]);

  // a process whose arguments cannot be read may hold a session: none is made
  const bin = fs.mkdtempSync(path.join(dir, "noargs-"));
  fs.writeFileSync(path.join(bin, "ps"), "#!/bin/sh\nexit 1\n", { mode: 0o755 });
  const PATH = process.env.PATH;
  process.env.PATH = `${bin}:${PATH}`;
  try {
    await startsFor([], "c1");
    assert.deepEqual(made, none);
  } finally {
    process.env.PATH = PATH;
  }

  // a screen that refuses the first select is asked again
  reset();
  process.argv = [...argv, "-m", "p/m"];
  process.env.CROSSCHAT_CHAT = "c1";
  try {
    const client = fakeClient();
    let selects = 0;
    client.tui.publish = async () => {
      if (++selects === 1) throw new Error("no screen yet");
    };
    const hooks = await load({ client });
    await waitFor("a second select", () => selects >= 2);
    await hooks.dispose();
  } finally {
    process.argv = argv;
    delete process.env.CROSSCHAT_CHAT;
  }
});
