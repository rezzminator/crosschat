// crosschat's OpenCode adapter, the whole of it: one `crosschat watch` child
// per OpenCode process, fed JSON lines for every session it hosts, answering
// the child's inject lines with promptAsync, plus the six crosschat_* tools.
// The line protocol is internal/capture/opencode.go and internal/waker/watch.go.
import { spawn } from "node:child_process";
import fs from "node:fs";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { fileURLToPath, pathToFileURL } from "node:url";

const LAUNCHER = fileURLToPath(new URL("./libexec/crosschat", import.meta.url));
const PLACEHOLDER_TITLE = "New session - ";
const LIST_TIMEOUT_MS = 60_000;
const UNSUPPORTED = /^([2-9]|\d{2,})\./; // package.json engines.opencode <2.0.0; 2.x changes the plugin interface

// logDir follows the plugin logging law, as internal/paths.LogDir does:
// $PLUGIN_LOG_DIR/crosschat, else {state}/logs; no home and no override is "" (logging off).
function logDir() {
  if (process.env.PLUGIN_LOG_DIR) return path.join(process.env.PLUGIN_LOG_DIR, "crosschat");
  if (process.env.CROSSCHAT_STATE) return path.join(process.env.CROSSCHAT_STATE, "logs");
  if (process.env.XDG_STATE_HOME) return path.join(process.env.XDG_STATE_HOME, "crosschat", "logs");
  return os.homedir() ? path.join(os.homedir(), ".local", "state", "crosschat", "logs") : "";
}

const LEVEL_FILES = { error: "errors.jsonl", warning: "warnings.jsonl", info: "info.jsonl" };
const ROW_MAX_BYTES = 4096;
const CAP_BYTES = 20971520;
const KEEP = 5;
const VERSION = (() => {
  try {
    return JSON.parse(fs.readFileSync(fileURLToPath(new URL("./package.json", import.meta.url)), "utf8")).version || "unknown";
  } catch {
    return "unknown";
  }
})();

// log appends one row of the plugin logging law to its level file, rotating
// it past 20 MiB; the TUI owns stdout and stderr, so nothing reaches the screen.
function log(level, msg, fields = {}) {
  try {
    const dir = logDir();
    if (!dir) return;
    const { session, ...detail } = fields;
    const row = { ts: new Date().toISOString(), plugin: "crosschat", version: VERSION, level, event: "opencode-plugin", msg, where: "opencode.js" };
    if (session) row.session = String(session);
    row.detail = { pid: process.pid, ...detail };
    let line = JSON.stringify(row);
    if (Buffer.byteLength(line) + 1 > ROW_MAX_BYTES) {
      row.detail = { pid: process.pid, cut: true };
      row.msg = msg.slice(0, 1024);
      line = JSON.stringify(row);
    }
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
    const file = path.join(dir, LEVEL_FILES[level] || LEVEL_FILES.info);
    let size = 0;
    try {
      size = fs.statSync(file).size;
    } catch {
      // no file yet
    }
    if (size > CAP_BYTES) {
      for (let i = KEEP - 1; i >= 1; i--) {
        try {
          fs.renameSync(`${file}.${i}`, `${file}.${i + 1}`);
        } catch {
          // a missing generation is fine
        }
      }
      fs.renameSync(file, `${file}.1`);
    }
    fs.appendFileSync(file, line + "\n", { mode: 0o600 });
  } catch {
    // a log that cannot be written never fails the engine
  }
}

// run executes the launcher (which honours CROSSCHAT_BIN) with args and input and resolves its stdout.
function run(args, input, timeoutMs) {
  return new Promise((resolve, reject) => {
    const child = spawn(LAUNCHER, args, { stdio: ["pipe", "pipe", "pipe"], timeout: timeoutMs });
    let out = "";
    let err = "";
    child.stdout.on("data", (d) => (out += d));
    child.stderr.on("data", (d) => (err += d));
    child.on("error", reject);
    child.on("close", (code) => resolve({ code, out, err }));
    child.stdin.on("error", () => {});
    child.stdin.end(input);
  });
}

// zodFrom is the zod OpenCode's tool args are written in: the plugin package's
// own, else a zod installed beside this file or in the OpenCode config dir.
async function zodFrom() {
  const configDir = process.env.OPENCODE_CONFIG_DIR || path.join(process.env.XDG_CONFIG_HOME || path.join(os.homedir(), ".config"), "opencode");
  const attempts = [
    async () => (await import("@opencode-ai/plugin")).tool.schema,
    async () => (await import("zod")).z,
    async () => {
      const m = await import(pathToFileURL(createRequire(path.join(configDir, "x.js")).resolve("zod")).href);
      return m.z || m;
    },
  ];
  for (const attempt of attempts) {
    try {
      const z = await attempt();
      if (z && typeof z.string === "function") return z;
    } catch {
      // try the next place
    }
  }
  return null;
}

// argsFrom turns a tool's JSON schema (flat properties) into OpenCode's zod args.
function argsFrom(z, schema) {
  const args = {};
  for (const [name, prop] of Object.entries(schema.properties || {})) {
    let t;
    if (prop.enum) t = z.enum(prop.enum);
    else if (prop.type === "boolean") t = z.boolean();
    else if (prop.type === "integer") {
      t = z.number().int();
      if (prop.minimum !== undefined) t = t.min(prop.minimum);
      if (prop.maximum !== undefined) t = t.max(prop.maximum);
    } else t = z.string();
    if (prop.description) t = t.describe(prop.description);
    args[name] = (schema.required || []).includes(name) ? t : t.optional();
  }
  return args;
}

// textOf joins the text parts of a message.
const textOf = (parts, sep) => (parts || []).filter((p) => p.type === "text" && typeof p.text === "string").map((p) => p.text).join(sep);

// lastAnswer is the text of the last assistant message that finished with stop.
function lastAnswer(messages) {
  for (let i = messages.length - 1; i >= 0; i--) {
    const { info, parts } = messages[i];
    if (info?.role === "assistant" && info.finish === "stop" && info.time?.completed) return textOf(parts, "");
  }
  return "";
}

async function toolsFrom(z) {
  const { code, out, err } = await run(["tool", "--list"], "", LIST_TIMEOUT_MS);
  if (code !== 0) throw new Error(`crosschat tool --list exited ${code}: ${err.trim()}`);
  const tools = {};
  for (const spec of JSON.parse(out)) {
    tools[`crosschat_${spec.name}`] = {
      description: spec.description,
      args: argsFrom(z, spec.input_schema),
      async execute(args, ctx) {
        const r = await run(["tool", spec.name, "--engine", "opencode", "--caller", ctx.sessionID], JSON.stringify(args ?? {}), 10 * 60_000);
        const text = (r.out || r.err).replace(/\n$/, "");
        // A failed run is a tool error, never an ordinary answer.
        if (r.code !== 0) throw new Error(text || `crosschat tool ${spec.name} exited ${r.code}`);
        return text;
      },
    };
  }
  return tools;
}

export const CrosschatPlugin = async ({ client }) => {
  if (typeof client?.session?.promptAsync !== "function" || typeof client.session.messages !== "function") {
    log("error", "the OpenCode client has no session.promptAsync or session.messages: crosschat stays off");
    return {};
  }
  let off = false;
  const children = new Set(); // sub-agent sessions: never chats
  const titles = new Map(); // last title seen per session

  const watch = spawn(LAUNCHER, ["watch", "--engine", "opencode", "--host-pid", String(process.pid)], { stdio: ["pipe", "pipe", "ignore"] });
  let watchUp = true;
  watch.on("error", (e) => {
    watchUp = false;
    log("error", "crosschat watch did not start", { error: String(e) });
  });
  watch.on("close", (code) => {
    watchUp = false;
    log("info", "crosschat watch ended", { code });
  });
  watch.stdin.on("error", (e) => log("error", "write to crosschat watch", { error: String(e) }));
  const send = (line) => {
    if (off || !watchUp || !watch.stdin.writable) return;
    watch.stdin.write(JSON.stringify(line) + "\n");
  };

  readline.createInterface({ input: watch.stdout }).on("line", async (raw) => {
    let line;
    try {
      line = JSON.parse(raw);
    } catch (e) {
      log("error", "malformed line from crosschat watch", { error: String(e) });
      return;
    }
    if (line.op !== "inject") return;
    try {
      // The SDK reports an HTTP failure as { error }, not by throwing: that is no delivery.
      const res = await client.session.promptAsync({ path: { id: line.session }, body: { parts: [{ type: "text", text: line.text }] } });
      if (res?.error) throw new Error(typeof res.error === "string" ? res.error : JSON.stringify(res.error));
      send({ op: "ack", id: line.id, ok: true });
    } catch (e) {
      log("error", "inject failed", { session: line.session, error: String(e) });
      send({ op: "ack", id: line.id, ok: false, error: String(e?.message || e) });
    }
  });

  // checkVersion turns the plugin off once a session reports OpenCode 2.x or later, the plugin
  // interface break; a session an older OpenCode created carries that older version and is fine.
  const checkVersion = (info) => {
    if (off || typeof info?.version !== "string" || !UNSUPPORTED.test(info.version)) return;
    off = true;
    log("error", "OpenCode version outside >=1.0.0 <2.0.0: crosschat stays off", { version: info.version });
    watch.stdin.end();
  };

  const onIdle = async (session) => {
    let answer = "";
    try {
      const res = await client.session.messages({ path: { id: session } });
      if (res?.error) throw new Error(typeof res.error === "string" ? res.error : JSON.stringify(res.error));
      answer = lastAnswer(res.data || []);
    } catch (e) {
      log("error", "read the last answer", { session, error: String(e) });
    }
    send({ op: "stop", session, answer });
  };

  const hooks = {
    event: async ({ event }) => {
      const p = event.properties || {};
      const info = p.info;
      checkVersion(info);
      switch (event.type) {
        case "session.created":
          if (!info?.id) break;
          if (info.parentID) children.add(info.id);
          else {
            titles.set(info.id, info.title);
            send({ op: "start", session: info.id, directory: info.directory, title: info.title });
          }
          break;
        case "session.idle":
          if (!children.has(p.sessionID)) await onIdle(p.sessionID);
          break;
        case "session.updated":
          if (!info?.id || typeof info.title !== "string" || info.parentID || children.has(info.id) || titles.get(info.id) === info.title) break;
          // a session this process never saw created is recorded by its first prompt; its title is kept for the next change
          if (titles.has(info.id) || !info.title.startsWith(PLACEHOLDER_TITLE)) send({ op: "title", session: info.id, title: info.title });
          titles.set(info.id, info.title);
          break;
        case "session.deleted": {
          const id = info?.id ?? p.sessionID;
          if (!id) break;
          if (!children.delete(id)) send({ op: "end", session: id, reason: "deleted" });
          titles.delete(id);
          break;
        }
      }
    },
    "chat.message": async (input, output) => {
      if (children.has(input.sessionID)) return;
      const m = input.model;
      send({ op: "prompt", session: input.sessionID, text: textOf(output?.parts, "\n"), model: m ? `${m.providerID}/${m.modelID}` : "" });
    },
    dispose: async () => {
      watch.stdin.end();
    },
  };

  const z = await zodFrom();
  if (!z) log("error", "no zod found beside the plugin or in the OpenCode config dir: the crosschat_* tools are off");
  else {
    try {
      hooks.tool = await toolsFrom(z);
    } catch (e) {
      log("error", "the crosschat_* tools are off", { error: String(e) });
    }
  }
  return hooks;
};
