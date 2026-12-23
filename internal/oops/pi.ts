// oops for pi: a snapshot around every step that can change files.
// Written by "oops setup pi". Run that again after moving or updating oops;
// changes made here are overwritten. "oops setup pi --remove" takes it out.
import { spawn } from "node:child_process";
import { homedir } from "node:os";
import { isAbsolute, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const OOPS = "oops";
const TIMEOUT_MS = 120_000;

// Only these change nothing, or are undo itself.
const READ_ONLY = new Set(["read", "grep", "find", "ls"]);
// Tools from other extensions and MCP servers, judged by their name.
const CHANGES_FILES = /write|edit|delete|remove|move|create|rename|copy|patch/i;
const PATH_KEY = /(path|file|dir|directory|folder|source|src|destination|dest|target|from|to)$/i;

/** The file pi's own tools would open for this path. */
function toAbsolute(path: string, cwd: string): string {
	let p = path;
	if (process.platform === "win32") {
		const m = /^\/(?:mnt\/|cygdrive\/)?([a-z])(?:\/([^\\]*))?$/i.exec(p); // Git Bash: /c/Users
		if (m) p = `${m[1].toUpperCase()}:\\${(m[2] ?? "").replaceAll("/", "\\")}`;
	}
	if (p === "~") return homedir();
	if (p.startsWith("~/") || (process.platform === "win32" && p.startsWith("~\\"))) p = join(homedir(), p.slice(2));
	if (p.startsWith("file://")) p = fileURLToPath(p);
	return isAbsolute(p) ? resolve(p) : resolve(cwd, p);
}

/** The step the way "oops hook" reads it, or undefined when it can't change files. */
function describe(tool: string, input: Record<string, unknown>, cwd: string) {
	if (tool === "bash") return { tool_name: "Bash", tool_input: { command: input.command } };
	if (tool === "powershell") return { tool_name: "PowerShell", tool_input: { command: input.command } };
	if (READ_ONLY.has(tool) || /(^|_)oops_/.test(tool)) return undefined;
	const name = tool === "write" ? "Write" : tool === "edit" ? "Edit" : tool;
	if (name === tool && !CHANGES_FILES.test(tool)) return undefined;
	const paths: Record<string, unknown> = {};
	for (const [key, value] of Object.entries(input)) {
		const all = (Array.isArray(value) ? value : [value]).filter(
			(v): v is string => typeof v === "string" && v !== "" && v.length < 4096 && !/[\n\0]|^(?!file:)[a-z]+:\/\//i.test(v),
		);
		if (!PATH_KEY.test(key) || all.length === 0) continue;
		const absolute = all.map((v) => toAbsolute(v, cwd));
		paths[key] = absolute.length === 1 ? absolute[0] : absolute;
	}
	return { tool_name: name, tool_input: paths };
}

type Answer = {
	systemMessage?: string;
	hookSpecificOutput?: { permissionDecision?: string; permissionDecisionReason?: string };
};

function runHook(message: object, cwd: string, signal?: AbortSignal): Promise<Answer> {
	return new Promise((done, fail) => {
		const child = spawn(OOPS, ["hook"], { cwd, signal, windowsHide: true, stdio: ["pipe", "pipe", "ignore"] });
		// Not spawn's own timeout: that one keeps pi from quitting when oops is missing.
		const timer = setTimeout(() => child.kill(), TIMEOUT_MS);
		let out = "";
		child.on("error", (err) => {
			clearTimeout(timer);
			fail(err);
		});
		child.stdin.on("error", () => {}); // it may stop before reading everything; "close" tells how it went
		child.stdout.setEncoding("utf8").on("data", (d: string) => (out += d));
		child.on("close", (code) => {
			clearTimeout(timer);
			if (code !== 0) return fail(new Error(code === null ? "it was stopped or took too long" : `it ended with code ${code}`));
			try {
				done(out.trim() ? JSON.parse(out) : {});
			} catch {
				fail(new Error("its answer made no sense"));
			}
		});
		child.stdin.end(JSON.stringify(message));
	});
}

export default function (pi: ExtensionAPI) {
	/** Steps with a "before" snapshot that still need the "after" one. */
	const open = new Map<string, object>();
	let warned = false;

	const tell = (ctx: ExtensionContext, text: string) => {
		if (ctx.hasUI) ctx.ui.notify(text, "warning");
		else console.error(text);
	};
	const broken = (ctx: ExtensionContext, err: unknown) => {
		if (warned) return;
		warned = true;
		const missing = (err as { code?: string })?.code === "ENOENT";
		tell(ctx, `oops: steps are NOT being backed up. ${missing ? `Could not start ${OOPS}. Install oops, then run: oops setup pi` : `oops failed: ${err instanceof Error ? err.message : err}`}`);
	};

	pi.on("tool_call", async (event, ctx) => {
		let answer: Answer;
		// pi blocks a tool when this handler throws. Trouble with oops must never stop the user's work.
		try {
			const step = describe(event.toolName, event.input as Record<string, unknown>, ctx.cwd);
			if (!step) return;
			const message = { ...step, session_id: ctx.sessionManager.getSessionId(), cwd: ctx.cwd, tool_use_id: event.toolCallId };
			answer = await runHook({ ...message, hook_event_name: "PreToolUse" }, ctx.cwd, ctx.signal);
			open.set(event.toolCallId, message);
			warned = false;
			if (answer.systemMessage) tell(ctx, answer.systemMessage);
		} catch (err) {
			if (!ctx.signal?.aborted) broken(ctx, err);
			return;
		}
		if (answer.hookSpecificOutput?.permissionDecision !== "ask") return;
		const reason = answer.hookSpecificOutput.permissionDecisionReason ?? "oops cannot undo this step.";
		// From here on, an error or no way to ask means "no".
		if (ctx.hasUI && (await ctx.ui.confirm("Run this without a backup?", reason, { signal: ctx.signal }))) return;
		open.delete(event.toolCallId);
		return { block: true, reason: `${reason} ${ctx.hasUI ? "The user said no." : "Nobody is here to approve it."}` };
	});

	const after = async (id: string, ctx: ExtensionContext) => {
		const message = open.get(id);
		if (!message) return;
		open.delete(id);
		try {
			// Runs even after Esc: a cancelled command may have changed files already.
			const answer = await runHook({ ...message, hook_event_name: "PostToolUse" }, ctx.cwd);
			if (answer.systemMessage) tell(ctx, answer.systemMessage);
		} catch (err) {
			broken(ctx, err);
		}
	};
	pi.on("tool_result", (event, ctx) => after(event.toolCallId, ctx));
	// Calls that end early never get a tool_result.
	pi.on("tool_execution_end", (event, ctx) => after(event.toolCallId, ctx));
}
