import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import load from "./omp/index.ts";

const PRINT_EXTENSION = "process.stdout.write(extension + '\\n');";

function fixture(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crosschat-omp-loader-"));
  const { CROSSCHAT_BIN, CROSSCHAT_HOME } = process.env;
  t.after(() => {
    for (const [name, value] of Object.entries({ CROSSCHAT_BIN, CROSSCHAT_HOME })) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
    fs.rmSync(dir, { recursive: true, force: true });
  });
  delete process.env.CROSSCHAT_BIN;
  process.env.CROSSCHAT_HOME = dir;
  const homeBin = path.join(dir, "bin", "crosschat");
  const extension = path.join(dir, "fake extension.mjs");
  fs.writeFileSync(extension, "export default (pi) => pi.start(pi);\n");
  const pi = { start: t.mock.fn() };
  const fakeBin = (program = PRINT_EXTENSION, binary = homeBin) => {
    fs.mkdirSync(path.dirname(binary), { recursive: true });
    const log = `${binary}.json`;
    fs.writeFileSync(binary, `#!/usr/bin/env node
require("node:fs").writeFileSync(${JSON.stringify(log)}, JSON.stringify(process.argv.slice(2)));
const extension = ${JSON.stringify(extension)};
${program}
`, { mode: 0o755 });
    return () => JSON.parse(fs.readFileSync(log, "utf8"));
  };
  return { dir, pi, fakeBin, starts: () => pi.start.mock.calls.map(({ arguments: [api] }) => api) };
}

test("the loader starts the extension from CROSSCHAT_HOME with the same API", async (t) => {
  const { pi, fakeBin, starts } = fixture(t);
  const argv = fakeBin();
  await load(pi);
  assert.deepEqual(argv(), ["omp-extension"]);
  assert.equal(starts().length, 1);
  assert.equal(starts()[0], pi);
});

test("CROSSCHAT_BIN wins over an installed binary in CROSSCHAT_HOME", async (t) => {
  const { dir, pi, fakeBin, starts } = fixture(t);
  fakeBin("process.exitCode = 7;");
  process.env.CROSSCHAT_BIN = path.join(dir, "local-crosschat");
  const argv = fakeBin(PRINT_EXTENSION, process.env.CROSSCHAT_BIN);
  await load(pi);
  assert.deepEqual(argv(), ["omp-extension"]);
  assert.equal(starts().length, 1);
});

test("without a binary the loader leaves the session alone", async (t) => {
  const { pi, starts } = fixture(t);
  await load(pi);
  assert.deepEqual(starts(), []);
});

test("a failing binary cannot start an extension even if it printed a path", async (t) => {
  const { pi, fakeBin, starts } = fixture(t);
  const argv = fakeBin(`${PRINT_EXTENSION} process.exitCode = 7;`);
  await assert.rejects(load(pi), { code: 7 });
  assert.deepEqual(argv(), ["omp-extension"]);
  assert.deepEqual(starts(), []);
});

test("a binary that prints no path does not start an extension", async (t) => {
  const { pi, fakeBin, starts } = fixture(t);
  const argv = fakeBin("");
  await assert.rejects(load(pi));
  assert.deepEqual(argv(), ["omp-extension"]);
  assert.deepEqual(starts(), []);
});

test("the loader stops a binary that takes more than 10 seconds", async (t) => {
  const { pi, fakeBin, starts } = fixture(t);
  // Without a timeout the binary would finish normally and the extension would start.
  const argv = fakeBin(`setTimeout(() => { ${PRINT_EXTENSION} }, 12_000);`);
  await assert.rejects(load(pi), { killed: true });
  assert.deepEqual(argv(), ["omp-extension"]);
  assert.deepEqual(starts(), []);
});
