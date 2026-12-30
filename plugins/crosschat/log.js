// The log of crosschat's in-process adapters (opencode.js, omp.js): the same
// files and rows as the binary's own.
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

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

// logger is the log function of the adapter file where, its rows named event.
export const logger = (event, where) => (level, msg, fields) => append(event, where, level, msg, fields);

// append writes one row of the plugin logging law to its level file, rotating
// it past 20 MiB; the TUI owns stdout and stderr, so nothing reaches the screen.
function append(event, where, level, msg, fields = {}) {
  try {
    const dir = logDir();
    if (!dir) return;
    const { session, ...detail } = fields;
    const row = { ts: new Date().toISOString(), plugin: "crosschat", version: VERSION, level, event, msg, where };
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
