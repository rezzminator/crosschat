import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, afterEach, before, beforeEach, test } from "node:test";

const SID = "01a20000-0000-7000-8000-000000000001";
const NEXT = "01a20000-0000-7000-8000-000000000002";
const fileOf = (id) => `/home-of-omp/sessions/-work-pier/2026-01-02T03-04-05-000Z_${id}.jsonl`;

// The stand-in for the crosschat binary, reached through the real launcher by CROSSCHAT_BIN: it logs each line it is
// fed and writes back the lines a test puts in FAKE_OUT; the line "die" ends it.
const FAKE_BIN = `#!/usr/bin/env node
const fs = require("node:fs");
const argv = process.argv.slice(2);
if (argv[0] === "tool") {
  if (argv[1] === "--list") process.stdout.write(process.env.FAKE_SPECS);
  else if (argv[1] === "end_chat") process.stdout.write("crosschat: no chat matches \\"x\\"\\n"), (process.exitCode = 4);
  else process.stdout.write("ran " + argv.slice(1).join(" ") + " " + fs.readFileSync(0, "utf8") + "\\n");
  return;
}
const log = (o) => fs.appendFileSync(process.env.FAKE_LOG, JSON.stringify(o) + "\\n");
log({ argv });
let buf = "", sent = 0;
const timer = setInterval(() => {
  const lines = fs.existsSync(process.env.FAKE_OUT) ? fs.readFileSync(process.env.FAKE_OUT, "utf8").split("\\n").slice(0, -1) : [];
  for (; sent < lines.length; sent++) lines[sent] === '"die"' ? process.exit(3) : process.stdout.write(lines[sent] + "\\n");
}, 10);
process.stdin.on("data", (d) => {
  buf += d;
  for (let i; (i = buf.indexOf("\\n")) >= 0; buf = buf.slice(i + 1)) log({ line: JSON.parse(buf.slice(0, i)) });
});
process.stdin.on("end", () => (clearInterval(timer), log({ closed: true })));
`;

const SPECS = [
  { name: "chats", description: "The chats.", read_only: true, input_schema: { type: "object", properties: { ended: { type: "boolean", description: "Ended too." } } } },
  { name: "end_chat", description: "End one.", read_only: false, input_schema: { type: "object", properties: { chat: { type: "string" } }, required: ["chat"] } },
];
const zod = { object: (shape) => shape, ...Object.fromEntries(["string", "boolean", "enum"].map((type) => [type, () => ({ type, describe(desc) { return { ...this, desc }; }, optional() { return { ...this, opt: true }; } })])) };

let dir, logFile, outFile, crosschat;
before(async () => {
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "crosschat-omp-"));
  fs.writeFileSync(path.join(dir, "fake-crosschat"), FAKE_BIN, { mode: 0o755 });
  Object.assign(process.env, { CROSSCHAT_BIN: path.join(dir, "fake-crosschat"), FAKE_SPECS: JSON.stringify(SPECS), CROSSCHAT_STATE: path.join(dir, "state"), PLUGIN_LOG_DIR: path.join(dir, "logs") });
  ({ default: crosschat } = await import("./omp.js"));
});
let n = 0;
beforeEach(() => {
  // A run from inside a chat carries that chat's identity: a test sets what it needs.
  for (const name of ["CROSSCHAT_CHAT", "CROSSCHAT_NAME", "CROSSCHAT_ENV", "CROSSCHAT_SESSION", "CROSSCHAT_OFF"]) delete process.env[name];
  logFile = path.join(dir, `fake-${++n}.jsonl`);
  outFile = path.join(dir, `out-${n}.jsonl`);
  Object.assign(process.env, { FAKE_LOG: logFile, FAKE_OUT: outFile });
});
// a test that failed midway leaves no child behind for the next one
afterEach(() => globalThis[Symbol.for("crosschat.omp")]?.close());
after(() => fs.rmSync(dir, { recursive: true, force: true }));

const seen = () => (fs.existsSync(logFile) ? fs.readFileSync(logFile, "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l)) : []);
const lines = () => seen().filter((l) => l.line).map((l) => l.line);
const acks = () => lines().filter((l) => l.op === "ack");
const tell = (line) => fs.appendFileSync(outFile, JSON.stringify(line) + "\n");
async function waitFor(what, cond) {
  for (const end = Date.now() + 5000; Date.now() < end; await new Promise((r) => setTimeout(r, 10))) {
    const v = cond();
    if (v) return v;
  }
  assert.fail(`timed out waiting for ${what}; the fake binary saw ${JSON.stringify(seen())}`);
}
const ackOf = (id) => waitFor(`the ack of ${id}`, () => acks().find((a) => a.id === id));

// omp is a process of omp with one session on its screen: the extension API of 19.8.16, every method of it recorded.
function omp({ agent = { kind: "main" }, mode = "tui", entries = [], title, extension = crosschat } = {}) {
  const calls = [];
  const handlers = new Map();
  const state = { id: SID, title, source: title && "auto", idle: true, draft: "", ticks: [], model: { provider: "p", id: "m" }, entries, returned: [] };
  const record = (name, answer) => (...args) => {
    calls.push([name, ...args]);
    return answer?.(...args);
  };
  const sessionManager = {
    getSessionId: () => state.id,
    getSessionFile: () => fileOf(state.id),
    getSessionName: () => state.title,
    getHeader: () => ({ titleSource: state.source }),
    getCwd: () => "/work/pier",
    getEntries: () => state.entries,
    getBranch: () => state.entries,
  };
  const ctx = {
    agent, mode, sessionManager,
    ui: new Proxy({}, { get: (_, name) => (name === "getEditorText" ? () => state.draft : record(`ui.${String(name)}`)) }),
    models: { resolve: (spec) => (spec === "p/other" || spec === "p/locked" ? { provider: "p", id: spec.slice(2) } : undefined) },
    get model() { return state.model; },
    isIdle: () => state.idle,
    setInterval: (fn) => state.ticks.push(fn),
    setTimeout: (fn, ms) => setTimeout(fn, ms),
    abort: record("abort", () => void setTimeout(() => (state.idle = true), 30)),
    shutdown: record("shutdown"),
    compact: record("compact", async () => {}),
  };
  const known = {
    zod,
    on: (event, handler) => handlers.set(event, [...(handlers.get(event) || []), handler]),
    sendUserMessage: record("sendUserMessage", async (text) => {
      if (text.includes("REFUSE")) throw new Error("Prompt was dropped");
    }),
    setSessionName: record("setSessionName", async (name) => Object.assign(state, { title: name, source: "user" })),
    setModel: record("setModel", async (m) => m.id !== "locked"),
    setThinkingLevel: record("setThinkingLevel"),
  };
  // whatever else the extension reaches for is recorded too, so no registration goes unseen
  const pi = new Proxy(known, { get: (api, name) => api[name] ?? record(String(name)) });
  extension(pi);
  const emit = async (type, event = {}, over = {}) => {
    for (const handler of handlers.get(type) || []) state.returned.push([type, await handler({ type, ...event }, { __proto__: ctx, ...over })]);
  };
  const user = (text, attribution = "user") => ({ role: "user", content: [{ type: "text", text }], attribution });
  const said = (text, stopReason = "stop", more = {}) => ({ role: "assistant", content: [{ type: "thinking", thinking: "hm" }, { type: "text", text }], stopReason, ...more });
  const prompt = async (text) => {
    state.idle = false;
    await emit("agent_start");
    await emit("message_start", { message: user(text) });
  };
  const end = async (message, more = {}) => {
    state.idle = true;
    await emit("agent_end", { messages: [user("x"), ...(message ? [message] : [])], ...more });
  };
  return { calls, state, handlers, emit, prompt, end, said, user, close: () => emit("session_shutdown"), called: (name) => calls.filter((c) => c[0] === name) };
}

const startLine = { op: "start", source: "startup", file: fileOf(SID), directory: "/work/pier", session: SID };

test("a session's start, prompt, answer, title and end become the lines of the protocol", async () => {
  process.env.CROSSCHAT_CHAT = "c-1";
  const o = omp({ entries: [{ type: "thinking_level_change", thinkingLevel: "medium", configured: "auto" }] });
  await o.emit("session_start");
  await o.prompt("Paint the pier");
  await o.emit("message_start", { message: o.said("Painted") }); // no prompt
  await o.emit("message_start", { message: { role: "toolResult", content: [] } });
  await o.end(o.said("Painted"));
  o.state.title = "Pier"; // omp's own title comes with no event
  for (const tick of o.state.ticks) tick();
  Object.assign(o.state, { title: "Mine", source: "user" });
  for (const tick of o.state.ticks) tick();
  for (const tick of o.state.ticks) tick(); // nothing new
  await o.close();
  await waitFor("the child's end", () => seen().some((l) => l.closed));
  assert.deepEqual(seen()[0].argv, ["watch", "--engine", "omp", "--host-pid", String(process.pid)]);
  assert.deepEqual(lines(), [
    { ...startLine, chat: "c-1" },
    { op: "busy", session: SID },
    { op: "prompt", text: "Paint the pier", model: "p/m", effort: "auto", session: SID },
    { op: "stop", answer: "Painted", session: SID },
    { op: "title", title: "Pier", session: SID },
    { op: "title", title: "Mine", renamed: true, session: SID },
  ]);
});

test("the extension gives a main chat its tools, and omp nothing else for the model", async () => {
  process.env.CROSSCHAT_NAME = "scout";
  const o = omp();
  await o.emit("session_start");
  await o.prompt("hi");
  await o.emit("tool_approval_requested", { approvalId: "a" });
  await o.emit("tool_execution_start", { toolName: "ask", toolCallId: "t" });
  await o.emit("session_before_switch", { reason: "new" });
  await o.emit("session_switch", { reason: "new" });
  await o.end(o.said("ok"));
  // registerCommand, setActiveTools, sendMessage, appendEntry and any other call would be recorded here
  assert.deepEqual(o.calls.map(([name, first]) => [name, first.name ?? first]), [["setSessionName", "scout"], ["registerTool", "chats"], ["registerTool", "end_chat"]]);
  const [chats, end] = o.called("registerTool").map(([, tool]) => tool);
  assert.deepEqual([chats.description, chats.label, chats.approval, chats.loadMode, chats.parameters.ended.type, chats.parameters.ended.desc, chats.parameters.ended.opt], ["The chats.", "chats", "read", "essential", "boolean", "Ended too.", true]);
  assert.deepEqual([end.label, end.approval, end.parameters.chat.type, end.parameters.chat.opt], ["end chat", "write", "string", undefined]);
  assert.deepEqual(await chats.execute("1", { ended: true }), { content: [{ type: "text", text: `ran chats --engine omp --caller ${SID} {"ended":true}` }] });
  await assert.rejects(end.execute("2", { chat: "x" }), { message: 'crosschat: no chat matches "x"' });
  await o.close();
  const mayAnswer = ["context", "before_agent_start", "before_provider_request", "input", "tool_call", "tool_call_final", "tool_result", "assistant_message", "session_stop", "session.compacting", "session_before_compact", "resources_discover"];
  assert.deepEqual([...o.handlers.keys()].filter((event) => mayAnswer.includes(event)), []);
  assert.deepEqual(o.state.returned.filter(([, value]) => value !== undefined), []);
});

test("a sub-agent's events are dropped, and it starts no child", async () => {
  const sub = omp({ agent: { kind: "sub", name: "explore" } });
  await sub.emit("session_start");
  await sub.prompt("sub task");
  await sub.close();
  assert.deepEqual(seen(), []);
  assert.deepEqual(sub.calls, []); // no tool either
  const o = omp();
  await o.emit("session_start");
  // an advisor's calls reach the main session's handlers under a sub-agent's identity
  await o.emit("tool_execution_start", { toolName: "ask", toolCallId: "t" }, { agent: { kind: "sub", id: "advisor" } });
  await sub.emit("agent_start");
  await o.close();
  await waitFor("the child's end", () => seen().some((l) => l.closed));
  assert.deepEqual(lines(), [startLine]);
});

test("how a turn ended decides its line", async () => {
  const o = omp();
  await o.emit("session_start");
  await waitFor("the start", () => lines().length === 1);
  const rows = [
    ["an answer", o.said("done"), {}, { op: "stop", answer: "done" }],
    ["one that waits for a background job", o.said("started it"), { willContinue: true, awaitingAsyncWork: true }, { op: "stop", answer: "started it" }],
    ["an error", o.said("", "error", { errorMessage: "overloaded" }), {}, { op: "fail", error: "overloaded" }],
    ["an interrupt", o.said("half", "aborted"), {}, { op: "fail", error: "the turn was interrupted before it answered" }],
    ["no answer at all", undefined, {}, { op: "idle" }],
  ];
  for (const [what, message, more, want] of rows) {
    const before = lines().length;
    await o.prompt("go");
    await o.end(o.said("again", "error"), { willContinue: true }); // omp tries again by itself
    await o.end(message, more);
    await o.end(message); // the run's end, told once more
    const got = await waitFor(what, () => lines().length >= before + 3 && lines().slice(before));
    assert.deepEqual(got.slice(2), [{ ...want, session: SID }], what);
  }
  // the end of one loop, told while the next one runs
  await o.prompt("go");
  await o.emit("agent_end", { messages: [o.said("early")] });
  await o.end(o.said("late"));
  await waitFor("the late answer", () => lines().at(-1).answer === "late");
  assert.equal(lines().filter((l) => l.answer === "early").length, 0);
  await o.close();
});

test("a waiting turn says for what, until the last of its questions is answered", async () => {
  const o = omp();
  await o.emit("session_start");
  await o.prompt("go");
  await o.emit("tool_approval_requested", { approvalId: "a1" });
  await o.emit("tool_execution_start", { toolName: "bash", toolCallId: "t0" });
  await o.emit("tool_execution_start", { toolName: "ask", toolCallId: "t1" });
  await o.emit("tool_execution_end", { toolName: "ask", toolCallId: "t1" });
  await o.emit("tool_approval_resolved", { approvalId: "a1" });
  await o.emit("plan_review_requested", { reviewId: "r1" });
  await o.emit("plan_review_resolved", { reviewId: "r1" });
  await o.close();
  await waitFor("the child's end", () => seen().some((l) => l.closed));
  assert.deepEqual(lines().filter((l) => l.op === "waiting").map((l) => l.for), ["permission", "question", "permission", "", "plan review", ""]);
});

test("each way to another session names how the chat goes on", async () => {
  const o = omp();
  await o.emit("session_start");
  const move = async (event, more, id) => {
    await o.emit(event.replace("session_", "session_before_"), more);
    o.state.id = id;
    for (const tick of o.state.ticks) tick(); // a look between the two events leaves the report to the second
    await o.emit(event, more);
  };
  await move("session_switch", { reason: "new" }, NEXT);
  await move("session_switch", { reason: "resume" }, SID);
  await move("session_switch", { reason: "fork" }, NEXT);
  await move("session_branch", { reason: "branch" }, SID);
  await move("session_branch", { reason: "btw" }, NEXT);
  await o.emit("agent_start"); // the switch is over
  await o.end(o.said("ok"));
  o.state.id = SID; // omp went on in a file of its own, and says so to nobody
  for (const tick of o.state.ticks) tick();
  await o.close();
  await waitFor("the child's end", () => seen().some((l) => l.closed));
  const starts = lines().filter((l) => l.op === "start").map((l) => [l.source, l.session, l.file]);
  assert.deepEqual(starts, [
    ["startup", SID], ["startup", NEXT], ["resume", SID], ["fork", NEXT], ["clear", SID], ["fork", NEXT], ["clear", SID],
  ].map(([source, id]) => [source, id, fileOf(id)]));
});

test("a session with messages is a resumed one, a skill a person runs is a prompt", async () => {
  const o = omp({ entries: [{ type: "message" }], title: "Pier" });
  await o.emit("session_start");
  await o.emit("message_start", { message: { role: "custom", customType: "skill-prompt", attribution: "user", content: "the skill's text", details: { prompt: "/skill:paint red" } } });
  await o.emit("message_start", { message: { role: "custom", customType: "async-result", attribution: "agent", content: "job done" } });
  await o.close();
  await waitFor("the child's end", () => seen().some((l) => l.closed));
  assert.deepEqual(lines(), [
    { ...startLine, source: "resume", title: "Pier" },
    { op: "prompt", text: "/skill:paint red", model: "p/m", effort: "", session: SID },
  ]);
});

test("a delivered message starts a turn when idle, joins a running one, and is given once", async () => {
  const o = omp();
  await o.emit("session_start");
  tell({ op: "inject", id: 1, session: SID, text: "mail", model: "p/x", variant: "high" });
  assert.deepEqual(await ackOf(1), { op: "ack", id: 1, ok: true });
  o.state.idle = false;
  tell({ op: "inject", id: 2, session: SID, text: "more" });
  await ackOf(2);
  tell({ op: "inject", id: 3, session: SID, text: "REFUSE" });
  assert.deepEqual(await ackOf(3), { op: "ack", id: 3, ok: false, error: "Prompt was dropped" });
  tell({ op: "inject", id: 4, session: NEXT, text: "for another" });
  assert.match((await ackOf(4)).error, /omp shows session/);
  assert.deepEqual(o.called("sendUserMessage"), [
    ["sendUserMessage", "mail", { deliverAs: "steer", attribution: "agent" }],
    ["sendUserMessage", "more", { deliverAs: "aside", attribution: "agent" }],
    ["sendUserMessage", "REFUSE", { deliverAs: "aside", attribution: "agent" }],
  ]);
  await o.close();
});

test("an interrupt aborts the turn and is answered once the session is idle", async () => {
  const o = omp();
  await o.emit("session_start");
  tell({ op: "do", id: 1, session: SID, kind: "interrupt" });
  assert.equal((await ackOf(1)).ok, true);
  assert.deepEqual(o.called("abort"), []); // nothing ran
  await o.prompt("go");
  tell({ op: "do", id: 2, session: SID, kind: "interrupt" });
  assert.equal((await ackOf(2)).ok, true);
  assert.equal(o.called("abort").length, 1);
  assert.equal(o.state.idle, true);
  await o.close();
});

test("rename, retune, commands and stop go through omp's own calls", async () => {
  const o = omp();
  await o.emit("session_start");
  const rows = [
    ["rename", "Plan", { ok: true }, [["setSessionName", "Plan"]]],
    ["retune", '{"model":"p/other","effort":"low"}', { ok: true }, [["setModel", { provider: "p", id: "other" }], ["setThinkingLevel", "low"]]],
    ["retune", '{"model":"nobody"}', { ok: false, error: 'omp knows no model "nobody"' }, []],
    ["retune", '{"model":"p/locked","effort":"low"}', { ok: false, error: "omp has no credentials for p/locked" }, [["setModel", { provider: "p", id: "locked" }]]],
    ["command", "/compact the pier", { ok: true }, [["compact", "the pier"]]],
    ["command", "/rename Dock", { ok: true }, [["setSessionName", "Dock"]]],
    ["command", "/new", { ok: false, error: "/new is a command of the screen alone", no_route: true }, []],
    ["paint", "", { ok: false, error: 'unknown op kind "paint"' }, []],
  ];
  let id = 0;
  for (const [kind, arg, ack, calls] of rows) {
    o.calls.length = 0;
    tell({ op: "do", id: ++id, session: SID, kind, arg });
    assert.deepEqual(await ackOf(id), { op: "ack", id, ...ack }, `${kind} ${arg}`);
    assert.deepEqual(o.calls, calls, `${kind} ${arg}`);
  }
  o.state.draft = "half a thought";
  tell({ op: "do", id: ++id, session: SID, kind: "command", arg: "/new" });
  assert.deepEqual(await ackOf(id), { op: "ack", id, ok: false, error: "the chat's input holds a draft", held: true });
  o.state.idle = false;
  o.calls.length = 0;
  tell({ op: "do", id: ++id, session: SID, kind: "stop" });
  assert.equal((await ackOf(id)).ok, true);
  await waitFor("the exit", () => o.called("shutdown").length);
  assert.deepEqual(o.calls, [["abort"], ["shutdown"]]);
  await o.close();
});

test("a stop for a session the screen has left is refused as such, and nothing is stopped", async () => {
  const o = omp();
  await o.emit("session_start");
  tell({ op: "do", id: 1, session: NEXT, kind: "stop" });
  assert.deepEqual(await ackOf(1), { op: "ack", id: 1, ok: false, error: `omp shows session ${SID}, not ${NEXT}`, other_session: true });
  await new Promise((r) => setTimeout(r, 150)); // past the wait a stop leaves for its ack
  assert.deepEqual(o.called("shutdown"), []);
  await o.close();
});

test("outside the screen a stop has no route", async () => {
  const o = omp({ mode: "json" });
  await o.emit("session_start");
  tell({ op: "do", id: 1, session: SID, kind: "stop" });
  assert.equal((await ackOf(1)).no_route, true);
  await o.close();
});

test("one process has one child: a second copy stays off, a reload keeps it", async () => {
  const o = omp();
  await o.emit("session_start");
  const { default: other } = await import("./omp.js?copy"); // a person's settings name the file too
  const copy = omp({ extension: other });
  await copy.emit("session_start");
  await copy.prompt("twice?");
  await o.emit("session_shutdown", { reason: "reload" });
  tell({ op: "inject", id: 1, session: SID, text: "mail" });
  assert.deepEqual(await ackOf(1), { op: "ack", id: 1, ok: false, error: "omp is loading its extensions anew" });
  const again = omp({ extension: other });
  await again.emit("session_start");
  tell({ op: "inject", id: 2, session: SID, text: "mail" });
  assert.equal((await ackOf(2)).ok, true);
  assert.equal(again.called("sendUserMessage").length, 1);
  assert.equal(o.called("sendUserMessage").length + copy.called("sendUserMessage").length, 0);
  await again.close();
  await waitFor("the child's end", () => seen().some((l) => l.closed));
  assert.equal(seen().filter((l) => l.argv).length, 1);
  assert.deepEqual(lines().filter((l) => l.op !== "ack"), [startLine, startLine]);
});

test("a child that died is replaced by the next loading, by one alone", async () => {
  const HUB = Symbol.for("crosschat.omp");
  const children = () => seen().filter((l) => l.argv).length;
  const die = async () => {
    tell("die");
    await waitFor("the child's death", () => !globalThis[HUB]);
    process.env.FAKE_OUT = outFile = `${outFile}.next`; // the next child is not told to die too
  };
  const first = omp();
  await first.emit("session_start");
  await die();
  await first.emit("session_shutdown", { reason: "reload" });
  const second = omp();
  await second.emit("session_start");
  tell({ op: "inject", id: 1, session: SID, text: "mail" });
  assert.equal((await ackOf(1)).ok, true);
  assert.equal(second.called("sendUserMessage").length, 1);
  assert.equal(children(), 2);
  // one that ends with a dead child leaves the child of another alone
  await die();
  const third = omp();
  await third.emit("session_start");
  await second.close();
  const fourth = omp();
  await fourth.emit("session_start");
  tell({ op: "inject", id: 2, session: SID, text: "more" });
  assert.equal((await ackOf(2)).ok, true);
  assert.equal(third.called("sendUserMessage").length, 1);
  assert.equal(children(), 3);
  await third.close();
});

test("a process crosschat runs for its own ends loads nothing", () => {
  process.env.CROSSCHAT_OFF = "1";
  assert.equal(omp().handlers.size, 0);
});
