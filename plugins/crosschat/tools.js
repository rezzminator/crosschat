// The tools of `crosschat tool --list` for an engine whose adapter registers them itself, OpenCode and omp: read once,
// each call one run of `crosschat tool NAME`.
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const LAUNCHER = fileURLToPath(new URL("./libexec/crosschat", import.meta.url));
const LIST_TIMEOUT_MS = 60_000;
const CALL_TIMEOUT_MS = 10 * 60_000;

// run executes the launcher (which honours CROSSCHAT_BIN) with args and input and resolves its stdout.
function run(args, input, timeout, signal) {
  return new Promise((resolve, reject) => {
    const child = spawn(LAUNCHER, args, { stdio: ["pipe", "pipe", "pipe"], timeout, signal });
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

// toolSpecs is every tool: name, description, input_schema, read_only.
export async function toolSpecs() {
  const { code, out, err } = await run(["tool", "--list"], "", LIST_TIMEOUT_MS);
  if (code !== 0) throw new Error(`crosschat tool --list exited ${code}: ${err.trim()}`);
  return JSON.parse(out);
}

// callTool runs tool name for session caller and resolves its text; a failed run is a tool error, never an ordinary answer.
export async function callTool(engine, name, caller, args, signal) {
  const r = await run(["tool", name, "--engine", engine, "--caller", caller], JSON.stringify(args ?? {}), CALL_TIMEOUT_MS, signal);
  const text = (r.out || r.err).replace(/\n$/, "");
  if (r.code !== 0) throw new Error(text || `crosschat tool ${name} exited ${r.code}`);
  return text;
}

// argsFrom turns a tool's JSON schema (flat properties: enum, boolean, else string) into an object of zod types.
export function argsFrom(z, schema) {
  const args = {};
  for (const [name, prop] of Object.entries(schema.properties || {})) {
    let t = prop.enum ? z.enum(prop.enum) : prop.type === "boolean" ? z.boolean() : z.string();
    if (prop.description) t = t.describe(prop.description);
    args[name] = (schema.required || []).includes(name) ? t : t.optional();
  }
  return args;
}
