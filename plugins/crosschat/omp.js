// crosschat's omp adapter, the whole of it: one `crosschat watch` child per omp
// process, fed JSON lines for the session on its screen, answering the child's
// inject lines with sendUserMessage and its do lines (interrupt, rename, retune,
// stop, command) with omp's own calls.
// It registers event handlers, none of which returns a value, and, in a main chat alone, the tools: omp's model sees
// crosschat only in them and in the messages delivered to it, a sub-agent's not at all.
// The line protocol is internal/capture/omp.go and internal/waker/watch.go.
import { spawn } from "node:child_process";
import readline from "node:readline";
import { fileURLToPath } from "node:url";
import { logger } from "./log.js";
import { argsFrom, callTool, toolSpecs } from "./tools.js";

const LAUNCHER = fileURLToPath(new URL("./libexec/crosschat", import.meta.url));
const IDLE_WAIT_MS = 6000; // an interrupt's wait for idle; the child's ack timeout is 10 s
const IDLE_POLL_MS = 50;
const COMMAND_WAIT_MS = 3000; // a compaction asks a model: past this it counts as taken
const FOLLOW_MS = 2000; // no event tells of a new title, nor of a session omp moved to a file of its own
const CLOSE_WAIT_MS = 1500; // omp gives a shutdown handler 2 s

const log = logger("omp-extension", "omp.js");

// NoRoute is an op nothing was done for: only the screen's input can.
class NoRoute extends Error {}
// Held is an op nothing was done for: the input holds a person's draft.
class Held extends Error {}
// OtherSession is an op nothing was done for: the screen shows another session than the one it is for.
class OtherSession extends Error {}

const later = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// textOf joins the text blocks of a message's content.
const textOf = (content, sep) => (typeof content === "string" ? content : (content || []).filter((b) => b.type === "text").map((b) => b.text).join(sep));

// promptOf is what a person or another chat said to the model in a message of the transcript, undefined for any other:
// a user message, or a skill a person ran, as they typed it.
function promptOf(message) {
  if (message.role === "user") return textOf(message.content, "\n");
  if (message.role === "custom" && message.customType === "skill-prompt" && message.attribution === "user") return message.details?.prompt || textOf(message.content, "\n");
}

// The watch child belongs to the process, not to one loading of this file: omp loads it anew on a reload, and a person's
// settings may name it beside the copy crosschat starts omp with. owner is the one session binding that is fed.
const HUB = Symbol.for("crosschat.omp");

function hubOf() {
  if (globalThis[HUB]) return globalThis[HUB];
  const child = spawn(LAUNCHER, ["watch", "--engine", "omp", "--host-pid", String(process.pid)], { stdio: ["pipe", "pipe", "ignore"] });
  const hub = { owner: null, up: true };
  // drop leaves the next loading of this file to start a child of its own; one that has done so keeps it.
  const drop = () => {
    if (globalThis[HUB] === hub) delete globalThis[HUB];
  };
  const down = new Promise((resolve) => {
    const ended = () => {
      hub.up = false;
      drop();
      resolve();
    };
    child.on("error", (e) => {
      log("error", "crosschat watch did not start", { error: String(e) });
      ended();
    });
    child.on("close", (code) => {
      log("info", "crosschat watch ended", { code });
      ended();
    });
  });
  child.stdin.on("error", (e) => log("error", "write to crosschat watch", { error: String(e) }));
  hub.send = (line) => {
    if (hub.up && child.stdin.writable) child.stdin.write(JSON.stringify(line) + "\n");
  };
  // close ends the child, which records the chat's end, and waits for it no longer than omp waits for this.
  hub.close = async () => {
    drop();
    child.stdin.end();
    await Promise.race([down, later(CLOSE_WAIT_MS)]);
  };
  readline.createInterface({ input: child.stdout }).on("line", async (raw) => {
    let line;
    try {
      line = JSON.parse(raw);
    } catch (e) {
      log("error", "malformed line from crosschat watch", { error: String(e) });
      return;
    }
    if (line.op !== "inject" && line.op !== "do") return;
    try {
      if (!hub.owner) throw new Error("omp is loading its extensions anew");
      await hub.owner(line);
      hub.send({ op: "ack", id: line.id, ok: true });
    } catch (e) {
      const known = e instanceof NoRoute || e instanceof Held || e instanceof OtherSession;
      if (!known) log("error", `${line.op} failed`, { session: line.session, kind: line.kind, error: String(e) });
      hub.send({ op: "ack", id: line.id, ok: false, error: String(e?.message || e), ...(e instanceof NoRoute && { no_route: true }), ...(e instanceof Held && { held: true }), ...(e instanceof OtherSession && { other_session: true }) });
    }
  });
  globalThis[HUB] = hub;
  return hub;
}

export default function crosschat(pi) {
  if (process.env.CROSSCHAT_OFF === "1") return; // a process crosschat runs for its own ends records and serves nothing

  let hub = null; // set while this loading of the file is the one that reports
  let live; // the context of the session's latest event
  let session = "";
  let title;
  let renamed = false;
  let busy = false;
  let moving = false; // between a switch asked for and its event: a new session id is that event's to report
  const waits = new Map(); // what the turn waits for a person to answer, by id
  let waiting = "";

  const send = (line) => hub.send({ ...line, session });

  const titled = () => {
    const name = live.sessionManager.getSessionName() || "";
    const theirs = live.sessionManager.getHeader()?.titleSource === "user";
    const changed = name !== title || theirs !== renamed;
    title = name;
    renamed = theirs;
    return { changed, fields: name ? { title: name, ...(theirs && { renamed: true }) } : {} };
  };

  const start = (source, chat) => {
    session = live.sessionManager.getSessionId();
    busy = false;
    moving = false;
    waits.clear();
    waiting = "";
    send({ op: "start", source, file: live.sessionManager.getSessionFile(), directory: live.sessionManager.getCwd(), ...titled().fields, ...(chat && { chat }) });
  };

  // follow reports what no event does: a session omp went on with in another file because a second omp holds this one,
  // which is the same chat, and a new title.
  const follow = () => {
    if (moving) return;
    if (live.sessionManager.getSessionId() !== session) start("clear");
    const { changed, fields } = titled();
    if (changed && fields.title) send({ op: "title", ...fields });
  };

  // on registers a handler for the main session's events alone: omp binds this file to every sub-agent too, and a
  // sub-agent is no chat. A failure is logged, never the session's; nothing is returned, as omp would act on it.
  const on = (event, handle) =>
    pi.on(event, async (e, ctx) => {
      if (ctx.agent?.kind !== "main" || (!hub && event !== "session_start")) return;
      live = ctx;
      try {
        await handle(e);
      } catch (error) {
        log("error", `${event} not reported`, { session, error: String(error?.stack || error) });
      }
    });

  const registerTools = async () => {
    for (const spec of await toolSpecs()) {
      pi.registerTool({
        name: spec.name,
        label: spec.name.replaceAll("_", " "),
        description: spec.description,
        parameters: pi.zod.object(argsFrom(pi.zod, spec.input_schema)),
        loadMode: "essential",
        approval: spec.read_only ? "read" : "write",
        execute: async (_id, args, signal) => ({ content: [{ type: "text", text: await callTool("omp", spec.name, session, args, signal) }] }),
      });
    }
  };

  on("session_start", async () => {
    if (hub) return;
    const found = hubOf();
    if (found.owner) {
      log("info", "this omp has crosschat already: a second copy stays off", { file: import.meta.url });
      return;
    }
    hub = found;
    hub.owner = perform;
    const { CROSSCHAT_CHAT: chat, CROSSCHAT_NAME: name } = process.env;
    delete process.env.CROSSCHAT_NAME; // the title of this session, not of one a shell of it starts
    live.setInterval(() => hub && follow(), FOLLOW_MS);
    start(live.sessionManager.getEntries().some((entry) => entry.type === "message") ? "resume" : "startup", chat);
    if (name && name !== title) await pi.setSessionName(name);
    follow();
    await registerTools();
  });
  for (const event of ["session_before_switch", "session_before_branch"]) {
    on(event, () => {
      moving = true;
    });
  }
  on("session_switch", (e) => start({ new: "startup", fork: "fork" }[e.reason] || "resume"));
  // going back to an earlier prompt goes on in a new session: the same chat, as after Claude Code's /clear
  on("session_branch", (e) => start(e.reason === "branch" ? "clear" : "fork"));

  on("agent_start", () => {
    moving = false; // a switch that was refused
    follow();
    if (!busy) send({ op: "busy" });
    busy = true;
  });
  on("message_start", ({ message }) => {
    const text = promptOf(message);
    if (text === undefined) return;
    const m = live.model;
    const effort = live.sessionManager.getBranch().findLast((entry) => entry.type === "thinking_level_change");
    busy = true;
    send({ op: "prompt", text, model: m ? `${m.provider}/${m.id}` : "", effort: effort?.configured || effort?.thinkingLevel || "" });
  });
  on("agent_end", (e) => {
    follow();
    // omp ends a loop it goes on with by itself (a retry, a compaction), and says so late when the next one runs already;
    // one that only waits for a background job has given its answer.
    if (!busy || (e.willContinue && !e.awaitingAsyncWork) || !live.isIdle()) return;
    busy = false;
    waits.clear();
    waiting = "";
    const last = e.messages.findLast((m) => m.role === "assistant" || promptOf(m) !== undefined);
    if (last?.role !== "assistant") send({ op: "idle" });
    else if (last.stopReason === "error") send({ op: "fail", error: last.errorMessage || "the turn ended in an error" });
    else if (last.stopReason === "aborted") send({ op: "fail", error: "the turn was interrupted before it answered" });
    else send({ op: "stop", answer: textOf(last.content, "") });
  });

  const wait = (id, what) => {
    if (what) waits.set(id, what);
    else waits.delete(id);
    const now = [...waits.values()].at(-1) || "";
    if (now !== waiting) send({ op: "waiting", for: now });
    waiting = now;
  };
  on("tool_approval_requested", (e) => wait(e.approvalId, "permission"));
  on("tool_approval_resolved", (e) => wait(e.approvalId));
  on("tool_execution_start", (e) => e.toolName === "ask" && wait(e.toolCallId, "question"));
  on("tool_execution_end", (e) => e.toolName === "ask" && wait(e.toolCallId));
  on("plan_review_requested", (e) => wait(e.reviewId, "plan review"));
  on("plan_review_resolved", (e) => wait(e.reviewId));

  on("session_shutdown", async (e) => {
    const ending = hub;
    hub = null;
    ending.owner = null;
    if (e.reason !== "reload") await ending.close(); // a reload's next loading takes the child over
  });

  const idleWithin = async (ms) => {
    for (const end = Date.now() + ms; !live.isIdle() && Date.now() < end; ) await later(IDLE_POLL_MS);
    return live.isIdle();
  };

  // command runs the commands omp has a call for; every other is the screen's own, typed there once its input is empty.
  const command = async (typed) => {
    const [, name, rest = ""] = /^\/(\S+)(?:\s+([\s\S]*))?$/.exec((typed || "").trim()) || [];
    if (!name) throw new Error(`${JSON.stringify(typed)} is no slash command`);
    if (name === "compact") {
      const done = live.compact(rest || undefined);
      done.catch((e) => log("error", "command failed", { session, command: name, error: String(e?.message || e) }));
      await Promise.race([done, later(COMMAND_WAIT_MS)]);
      return;
    }
    if (name === "rename" && rest) return pi.setSessionName(rest);
    if (live.mode === "tui" && live.ui.getEditorText().trim()) throw new Held("the chat's input holds a draft");
    throw new NoRoute(`/${name} is a command of the screen alone`);
  };

  const retune = async ({ model, effort }) => {
    if (model) {
      const found = live.models.resolve(model);
      if (!found) throw new Error(`omp knows no model ${JSON.stringify(model)}`);
      if (!(await pi.setModel(found))) throw new Error(`omp has no credentials for ${model}`);
    }
    if (effort) pi.setThinkingLevel(effort);
  };

  // perform does one line of the child for the session on the screen.
  const perform = async (line) => {
    if (line.session !== live.sessionManager.getSessionId()) throw new OtherSession(`omp shows session ${live.sessionManager.getSessionId()}, not ${line.session}`);
    if (line.op === "inject") {
      // Taken when omp has it queued, which starts a turn of an idle session: without deliverAs the promise would end with
      // that turn. In a running one, an aside goes in at the next step and stops no tool. attribution keeps a relayed text
      // from reading as the person's own: no @file or keyword of it is acted on.
      await pi.sendUserMessage(line.text, { deliverAs: live.isIdle() ? "steer" : "aside", attribution: "agent" });
      return;
    }
    switch (line.kind) {
      case "interrupt":
        if (live.isIdle()) return;
        live.abort();
        if (!(await idleWithin(IDLE_WAIT_MS))) throw new Error(`the session was still busy ${IDLE_WAIT_MS / 1000}s after the abort`);
        return;
      case "rename":
        await pi.setSessionName(line.arg);
        return;
      case "retune":
        await retune(JSON.parse(line.arg));
        return;
      case "stop":
        if (live.mode !== "tui") throw new NoRoute(`omp has no exit to ask for in ${live.mode} mode`);
        // the exit takes this process, so the ack goes out first; omp exits once its turn is over
        live.setTimeout(() => {
          if (!live.isIdle()) live.abort();
          live.shutdown();
        }, 100);
        return;
      case "command":
        await command(line.arg);
        return;
      default:
        throw new Error(`unknown op kind ${JSON.stringify(line.kind)}`);
    }
  };
}
