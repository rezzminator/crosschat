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
exports.z = { string: () => mk("string"), boolean: () => mk("boolean"), number: () => mk("number"), enum: (values) => mk("enum", { values }) };
`;

let dir, logFile, plugin;
before(async () => {
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "crosschat-oc-"));
  logFile = path.join(dir, "fake.jsonl");
  fs.writeFileSync(path.join(dir, "fake-crosschat"), FAKE_BIN, { mode: 0o755 });
  fs.mkdirSync(path.join(dir, "config", "node_modules", "zod"), { recursive: true });
  fs.writeFileSync(path.join(dir, "config", "node_modules", "zod", "package.json"), '{"name":"zod","main":"index.js"}');
  fs.writeFileSync(path.join(dir, "config", "node_modules", "zod", "index.js"), FAKE_ZOD);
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
  const calls = { promptAsync: [], messages: [] };
  return {
    calls,
    session: {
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
  await hooks.event({ event: { type: "session.deleted", properties: { info: { id: SID } } } });
  await hooks.dispose();
  await waitFor("watch closed", () => fakeLines().some((l) => l.closed));
  assert.deepEqual(watchLines(), [
    { op: "start", session: SID, directory: "/work/demo", title: "New session - 2026-12-21T12:43:07.365Z" },
    { op: "prompt", session: SID, text: "say\nhi", model: "opencode/deepseek-v4.1-flash-free" },
    { op: "stop", session: SID, answer: "hi there" },
    { op: "title", session: SID, title: "Greeting" },
    { op: "end", session: SID, reason: "deleted" },
  ]);
  assert.deepEqual(client.calls.messages, [{ path: { id: SID } }]);
  assert.deepEqual(fakeLines()[0].argv, ["watch", "--engine", "opencode", "--host-pid", String(process.pid)]);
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
  assert.deepEqual(Object.keys(hooks.tool), ["crosschat_ls", "crosschat_call", "crosschat_whoami"]);
  assert.equal(hooks.tool.crosschat_call.description, "Send a message.");
  const { args } = hooks.tool.crosschat_call;
  assert.equal(args.to.type, "string");
  assert.equal(args.to.desc, "Receiver.");
  assert.equal(args.to.opt, undefined);
  assert.deepEqual([args.wait.type, args.wait.isInt, args.wait.lo, args.wait.hi, args.wait.opt], ["number", true, 0, 600, true]);
  assert.deepEqual(hooks.tool.crosschat_ls.args.engine.values, ["claude", "codex", "opencode"]);
  assert.equal(hooks.tool.crosschat_ls.args.all.opt, true);
  const out = await hooks.tool.crosschat_call.execute({ to: "a", message: "m" }, { sessionID: SID });
  assert.equal(out, `ran call --engine opencode --caller ${SID} stdin={"to":"a","message":"m"}`);
  await assert.rejects(hooks.tool.crosschat_whoami.execute({}, { sessionID: SID }), { message: "crosschat: no chat recorded for this session" });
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
