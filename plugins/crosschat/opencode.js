// crosschat's OpenCode adapter, the whole of it: one `crosschat watch` child
// per OpenCode process, fed JSON lines for every session it hosts, answering
// the child's inject lines with promptAsync and its do lines (interrupt, rename,
// select, stop, command) with the client's own calls, plus the crosschat_* tools and the
// chat commands of ./commands.
// The line protocol is internal/capture/opencode.go and internal/waker/watch.go.
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { fileURLToPath, pathToFileURL } from "node:url";

const LAUNCHER = fileURLToPath(new URL("./libexec/crosschat", import.meta.url));
const PLACEHOLDER_TITLE = "New session - ";
const LIST_TIMEOUT_MS = 60_000;
const IDLE_WAIT_MS = 6000; // an interrupt's wait for idle; the child's ack timeout is 10 s
const IDLE_POLL_MS = 50;
const COMMAND_WAIT_MS = 3000; // a command answers when its whole turn ended: past this it counts as taken
const TITLE_LANDS_MS = 60_000; // OpenCode asks a model for a session's title; it took 9 s on a slow one
const SHOW_MS = 15_000; // a screen under load took 5 s to come up
const SHOW_EVERY_MS = 500;
const COMMANDS_DIR = fileURLToPath(new URL("./commands/", import.meta.url));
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

// typeFrom turns one JSON schema property into its zod type: enum, boolean,
// integer with bounds, array of items, object of string values, else string.
function typeFrom(z, prop) {
  let t;
  if (prop.enum) t = z.enum(prop.enum);
  else if (prop.type === "boolean") t = z.boolean();
  else if (prop.type === "integer") {
    t = z.number().int();
    if (prop.minimum !== undefined) t = t.min(prop.minimum);
    if (prop.maximum !== undefined) t = t.max(prop.maximum);
  } else if (prop.type === "array") {
    t = z.array(typeFrom(z, prop.items || {}));
    if (prop.minItems !== undefined) t = t.min(prop.minItems);
  } else if (prop.type === "object") t = z.record(z.string(), typeFrom(z, prop.additionalProperties || {}));
  else t = z.string();
  return prop.description ? t.describe(prop.description) : t;
}

// argsFrom turns a tool's JSON schema (flat properties) into OpenCode's zod args.
function argsFrom(z, schema) {
  const args = {};
  for (const [name, prop] of Object.entries(schema.properties || {})) {
    const t = typeFrom(z, prop);
    args[name] = (schema.required || []).includes(name) ? t : t.optional();
  }
  return args;
}

// commandsFrom reads ./commands/*.md (a frontmatter with description, then the
// body) as OpenCode command templates named crosschat-{file}; no directory is no commands.
// The bodies name the binary as Claude Code's "${CLAUDE_PLUGIN_ROOT}/libexec/crosschat",
// which OpenCode never fills in: each becomes this plugin's absolute LAUNCHER.
function commandsFrom(dir) {
  const commands = {};
  let files = [];
  try {
    files = fs.readdirSync(dir).filter((f) => f.endsWith(".md")).sort();
  } catch (e) {
    if (e.code !== "ENOENT") log("error", "read the chat commands", { dir, error: String(e) });
  }
  for (const f of files) {
    const m = /^---\n([\s\S]*?)\n---\n([\s\S]*)$/.exec(fs.readFileSync(path.join(dir, f), "utf8"));
    if (!m) {
      log("error", "a chat command has no frontmatter", { file: f });
      continue;
    }
    const description = /^description:\s*(.*)$/m.exec(m[1])?.[1].trim().replace(/^(["'])(.*)\1$/, "$2");
    const template = m[2].trim().replaceAll("${CLAUDE_PLUGIN_ROOT}/libexec/crosschat", LAUNCHER);
    commands[`crosschat-${f.slice(0, -3)}`] = { template, ...(description ? { description } : {}) };
  }
  return commands;
}

// ownArgs is this process's command line: argv, or when the TUI runs the plugin in a worker whose argv
// holds none of it, the process's own line from ps.
function ownArgs() {
  if (process.argv.length > 2) return process.argv;
  const ps = spawnSync("ps", ["-o", "args=", "-p", String(process.pid)], { encoding: "utf8" });
  return ps.status === 0 ? ps.stdout.trim().split(/\s+/) : [];
}

// resumedSession is the session `-s ID` or `--session ID` names in argv, "" for none or a fork of it.
function resumedSession(argv) {
  if (argv.includes("--fork")) return "";
  for (let i = 0; i < argv.length; i++) {
    if ((argv[i] === "-s" || argv[i] === "--session") && /^ses_/.test(argv[i + 1] || "")) return argv[i + 1];
    if (argv[i].startsWith("--session=")) return argv[i].slice("--session=".length);
  }
  return "";
}

// opensEmpty tells a screen that starts with no session from one that is given a session, a prompt or a turn to run.
const opensEmpty = (argv) => argv.length > 0 && !argv.some((a) => ["run", "serve", "-s", "-c", "--continue", "--fork"].includes(a) || /^--(session|prompt)(=|$)/.test(a));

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

// NoRoute is an op nothing was done for: only the screen's input can.
class NoRoute extends Error {}

export const CrosschatPlugin = async ({ client }) => {
  if (process.env.CROSSCHAT_OFF === "1") return {}; // a process crosschat runs for its own ends records and serves nothing
  if (typeof client?.session?.promptAsync !== "function" || typeof client.session.messages !== "function") {
    log("error", "the OpenCode client has no session.promptAsync or session.messages: crosschat stays off");
    return {};
  }
  let off = false;
  const children = new Set(); // sub-agent sessions: never chats
  const titles = new Map(); // last title seen per session
  const named = new Map(); // session -> { title, at } of a crosschat name OpenCode's own first title may still overwrite
  const unprompted = new Set(); // sessions created here that hold no prompt yet
  const status = new Map(); // session -> busy | retry | idle
  let chat = process.env.CROSSCHAT_CHAT || ""; // the pending chat crosschat minted for this process, bound once
  const bound = (line) => {
    if (!chat) return line;
    const l = { ...line, chat };
    chat = "";
    return l;
  };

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

  // A process crosschat opened on an existing session (`-s SESSION`, not a fork) sees no session.created for it:
  // its start line is sent now, which also binds the process to its chat.
  const resumed = resumedSession(ownArgs());
  if (chat && resumed) send(bound({ op: "start", session: resumed }));

  readline.createInterface({ input: watch.stdout }).on("line", async (raw) => {
    let line;
    try {
      line = JSON.parse(raw);
    } catch (e) {
      log("error", "malformed line from crosschat watch", { error: String(e) });
      return;
    }
    try {
      if (line.op === "inject") await inject(line);
      else if (line.op === "do") await perform(line);
      else return;
      send({ op: "ack", id: line.id, ok: true });
    } catch (e) {
      if (!(e instanceof NoRoute)) log("error", `${line.op} failed`, { session: line.session, kind: line.kind, error: String(e) });
      send({ op: "ack", id: line.id, ok: false, error: String(e?.message || e), ...(e instanceof NoRoute && { no_route: true }) });
    }
  });

  // The SDK reports an HTTP failure as { error }, not by throwing: that is no delivery.
  const checked = (res) => {
    if (res?.error) throw new Error(typeof res.error === "string" ? res.error : JSON.stringify(res.error));
    return res;
  };

  // inject sends the text as a prompt, with the chat's model and variant when the line has them;
  // a tuned prompt the server refused (an error response: nothing was queued) is sent once more
  // without the tuning. A thrown failure may come after OpenCode took the prompt: no retry, so
  // no message goes in twice.
  const inject = async (line) => {
    const body = { parts: [{ type: "text", text: line.text }] };
    const tuned = { ...body };
    const slash = typeof line.model === "string" ? line.model.indexOf("/") : -1;
    if (slash > 0) tuned.model = { providerID: line.model.slice(0, slash), modelID: line.model.slice(slash + 1) };
    if (line.variant) tuned.variant = line.variant;
    const res = await client.session.promptAsync({ path: { id: line.session }, body: tuned });
    if (!res?.error || (!tuned.model && !tuned.variant)) {
      checked(res);
      return;
    }
    log("error", "tuned inject refused; sent without the tuning", { session: line.session, error: JSON.stringify(res.error) });
    checked(await client.session.promptAsync({ path: { id: line.session }, body }));
  };

  const showSession = async (session) => checked(await client.tui.publish({ body: { type: "tui.session.select", properties: { sessionID: session } } }));

  const idleWithin = async (session, ms) => {
    for (const end = Date.now() + ms; Date.now() < end; await new Promise((r) => setTimeout(r, IDLE_POLL_MS))) {
      if ((status.get(session) ?? "idle") === "idle") return true;
    }
    return (status.get(session) ?? "idle") === "idle";
  };

  // runCommand runs "/name args" as a session call: /compact by summarize, a command of the server's list by
  // command. The rest (/new, /models, ...) are the screen's own, which acts on whatever session it shows: no route.
  const runCommand = async ({ session, arg }) => {
    const typed = /^\/(\S+)(?:\s+([\s\S]*))?$/.exec((arg || "").trim());
    if (!typed) throw new Error(`${JSON.stringify(arg)} is no slash command`);
    const [, name, rest = ""] = typed;
    let call;
    if ((name === "compact" || name === "summarize") && !rest) {
      const last = (checked(await client.session.messages({ path: { id: session } })).data || []).findLast((m) => m.info?.role === "assistant");
      if (!last) throw new NoRoute(`/${name}: the session holds no answer yet`);
      call = client.session.summarize({ path: { id: session }, body: { providerID: last.info.providerID, modelID: last.info.modelID } });
    } else {
      const known = checked(await client.command.list()).data || [];
      if (!known.some((c) => c.name === name)) throw new NoRoute(`/${name} is a command of the screen alone`);
      call = client.session.command({ path: { id: session }, body: { command: name, arguments: rest } });
    }
    const done = call.then(checked);
    done.catch((e) => log("error", "command failed", { session, command: name, error: String(e?.message || e) }));
    await Promise.race([done, new Promise((r) => setTimeout(r, COMMAND_WAIT_MS))]);
  };

  // perform runs one do line; abort drops what OpenCode had queued, so the ack comes once the session is idle.
  const perform = async (line) => {
    switch (line.kind) {
      case "interrupt":
        // aborted whatever status this plugin last saw: crosschat asks only for a turn its record holds
        // busy, and the busy status event can arrive after the prompt that started that turn
        checked(await client.session.abort({ path: { id: line.session } }));
        if (!(await idleWithin(line.session, IDLE_WAIT_MS))) throw new Error(`the session was still busy ${IDLE_WAIT_MS / 1000}s after the abort`);
        return;
      case "rename":
        if (!unprompted.has(line.session) && (titles.get(line.session) || PLACEHOLDER_TITLE).startsWith(PLACEHOLDER_TITLE)) named.set(line.session, { title: line.arg, at: Date.now() });
        checked(await client.session.update({ path: { id: line.session }, body: { title: line.arg } }));
        return;
      case "select":
        await showSession(line.session);
        return;
      case "stop":
        // the exit takes this process, so the ack goes out first
        setTimeout(() => client.tui.publish({ body: { type: "tui.command.execute", properties: { command: "app.exit" } } }).catch((e) => log("error", "app.exit failed", { error: String(e) })), 100);
        return;
      case "command":
        await runCommand(line);
        return;
      default:
        throw new Error(`unknown op kind ${JSON.stringify(line.kind)}`);
    }
  };

  // openFirst gives a chat crosschat opened with no prompt its session at once and shows it: OpenCode makes one only at
  // the first prompt, and a message goes into a session.
  // shortcut: no event tells when the screen is up, and it drops a select that comes before, so the select is repeated
  // for SHOW_MS or until another session begins; once OpenCode reports its screen, one select then does.
  const openFirst = async () => {
    const { id } = checked(await client.session.create({ body: {} })).data;
    let failed;
    for (const end = Date.now() + SHOW_MS; Date.now() < end && !off && watchUp && [...titles.keys()].every((other) => other === id); ) {
      try { // a screen not up yet may refuse the select
        await showSession(id);
        failed = undefined;
      } catch (e) {
        failed = e;
      }
      await new Promise((r) => setTimeout(r, SHOW_EVERY_MS));
    }
    if (failed) log("error", "the first session could not be shown", { error: String(failed?.message || failed) });
  };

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
            titles.set(info.id, typeof info.title === "string" ? info.title : PLACEHOLDER_TITLE);
            unprompted.add(info.id);
            send(bound({ op: "start", session: info.id, directory: info.directory, title: info.title }));
          }
          break;
        case "session.status":
          if (p.sessionID && p.status?.type) status.set(p.sessionID, p.status.type);
          break;
        case "session.idle":
          status.set(p.sessionID, "idle");
          if (!children.has(p.sessionID)) await onIdle(p.sessionID);
          break;
        case "permission.asked":
        case "question.asked":
        case "permission.replied":
        case "question.replied":
        case "question.rejected":
          if (p.sessionID && !children.has(p.sessionID)) send({ op: "waiting", session: p.sessionID, for: event.type.endsWith(".asked") ? event.type.split(".")[0] : "" });
          break;
        case "session.updated":
          if (!info?.id || typeof info.title !== "string" || info.parentID || children.has(info.id) || titles.get(info.id) === info.title) break;
          // a session this process never saw created is recorded by its first prompt; its title is kept for the next change
          if (titles.has(info.id) || !info.title.startsWith(PLACEHOLDER_TITLE)) {
            // OpenCode titles a session once, from its first prompt while the placeholder stands (that title can land after a
            // crosschat name set meanwhile): any other change is a person's
            const late = named.get(info.id);
            const own = late && late.title !== info.title && Date.now() - late.at <= TITLE_LANDS_MS;
            if (late?.title !== info.title) named.delete(info.id);
            const renamed = !own && (unprompted.has(info.id) || (titles.has(info.id) && !titles.get(info.id).startsWith(PLACEHOLDER_TITLE)));
            send({ op: "title", session: info.id, title: info.title, ...(renamed && { renamed }) });
          }
          titles.set(info.id, info.title);
          break;
        case "session.deleted": {
          const id = info?.id ?? p.sessionID;
          if (!id) break;
          if (!children.delete(id)) send({ op: "end", session: id, reason: "deleted" });
          titles.delete(id);
          named.delete(id);
          unprompted.delete(id);
          status.delete(id);
          break;
        }
      }
    },
    "chat.message": async (input, output) => {
      if (children.has(input.sessionID)) return;
      unprompted.delete(input.sessionID);
      const m = input.model;
      send(bound({ op: "prompt", session: input.sessionID, text: textOf(output?.parts, "\n"), model: m ? `${m.providerID}/${m.modelID}` : "" }));
    },
    // the shell commands the model runs know their session: crosschat run from them is that chat
    "shell.env": async (input, output) => {
      if (input?.sessionID && !children.has(input.sessionID)) output.env.CROSSCHAT_SESSION = input.sessionID;
    },
    config: async (cfg) => {
      cfg.command = { ...commandsFrom(COMMANDS_DIR), ...cfg.command };
    },
    dispose: async () => {
      watch.stdin.end();
    },
  };

  if (chat && opensEmpty(ownArgs())) void openFirst().catch((e) => log("error", "no first session: the chat takes messages from its first prompt on", { error: String(e?.message || e) }));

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
