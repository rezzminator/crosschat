// Load the installed crosschat adapter into an omp chat started outside crosschat.
// The adapter keeps one active binding when more than one copy is loaded.
// This loader adds no context of its own and does nothing without crosschat's binary.

import { execFile } from "node:child_process";
import { existsSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { promisify } from "node:util";

const LIMIT_MS = 10_000;
const exec = promisify(execFile);

export default async function (pi: unknown): Promise<void> {
	const binary = process.env.CROSSCHAT_BIN || join(process.env.CROSSCHAT_HOME || join(homedir(), ".local/share/crosschat"), "bin/crosschat");
	if (!existsSync(binary)) return;
	const { stdout } = await exec(binary, ["omp-extension"], { timeout: LIMIT_MS });
	// The installed binary selects the adapter for its own version.
	const crosschat = (await import(pathToFileURL(stdout.trim()).href)) as { default(pi: unknown): void };
	crosschat.default(pi);
}
