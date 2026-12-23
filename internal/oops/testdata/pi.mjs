// Plays pi's part: loads the real extension and sends it the events pi sends.
// Started by TestPiExtension with: extension, oops program, empty folder.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const [extension, oops, root] = process.argv.slice(2);
const project = join(root, "project");
const outside = join(root, "outside");
mkdirSync(project);
mkdirSync(outside);

async function load(file) {
	const on = {};
	(await import(pathToFileURL(file))).default({ on: (name, fn) => (on[name] = fn) });
	return on;
}
let n = 0;
function session(on, { hasUI = true, answer = true } = {}) {
	const said = [];
	const asked = [];
	const id = `pi-test-${++n}`;
	const ctx = {
		cwd: project, hasUI, signal: undefined, sessionManager: { getSessionId: () => id },
		ui: { notify: (m) => said.push(m), confirm: async (title, m) => (asked.push(m), answer) },
	};
	const before = (toolCallId, toolName, input) => on.tool_call({ toolCallId, toolName, input }, ctx);
	return { ctx, said, asked, before,
		async step(toolName, input, act, end = "tool_result") {
			const toolCallId = `call-${++n}`;
			const r = await before(toolCallId, toolName, input);
			if (!r?.block) act?.();
			await on[end]({ toolCallId, toolName, input }, ctx);
			return r;
		} };
}
const undo = (path) => execFileSync(oops, ["undo", "--agent", path], { cwd: project });
const file = (name, text = "mine") => (writeFileSync(join(outside, name), text), join(outside, name));
const on = await load(extension);

const checks = {
	async "write, with every way pi accepts a path"() {
		const s = session(on);
		for (const [name, path] of [["rel.md", "../outside/rel.md"], ["abs.md", join(outside, "abs.md")], ["url.md", pathToFileURL(join(outside, "url.md")).href]]) {
			const f = file(name);
			assert.equal(await s.step("write", { path, content: "x" }, () => writeFileSync(f, "agent")), undefined);
			undo(f);
			assert.equal(readFileSync(f, "utf8"), "mine", name);
		}
		const f = join(homedir(), "in-home.md");
		writeFileSync(f, "mine");
		await s.step("edit", { path: "~/in-home.md", edits: [] }, () => writeFileSync(f, "agent"));
		undo(f);
		assert.equal(readFileSync(f, "utf8"), "mine");
		assert.deepEqual(s.said, []);
	},
	async "bash and powershell deleting outside the project"() {
		const s = session(on);
		for (const [tool, command] of [["bash", "rm ../outside/gone.md"], ["powershell", "Remove-Item ../outside/gone.md"]]) {
			const f = file("gone.md");
			await s.step(tool, { command }, () => rmSync(f));
			undo(f);
			assert.ok(existsSync(f), tool);
		}
	},
	async "a cancelled command is still recorded"() {
		const f = file("half.md");
		await session(on).step("bash", { command: "rm ../outside/half.md" }, () => rmSync(f), "tool_execution_end");
		undo(f);
		assert.ok(existsSync(f));
	},
	async "two steps at once"() {
		const s = session(on);
		const [a, b] = [file("a.md"), file("b.md")];
		await s.before("a", "write", { path: a });
		await s.before("b", "write", { path: b });
		writeFileSync(a, "agent");
		writeFileSync(b, "agent");
		await Promise.all(["b", "a"].map((toolCallId) => on.tool_result({ toolCallId }, s.ctx)));
		for (const f of [a, b]) {
			undo(f);
			assert.equal(readFileSync(f, "utf8"), "mine");
		}
	},
	async "asks before what can't be undone"() {
		const command = "rm -rf ~"; // never run, only shown to oops
		const yes = session(on);
		assert.equal(await yes.step("bash", { command }), undefined);
		assert.match(yes.asked[0], /cannot undo/);
		assert.equal((await session(on, { answer: false }).step("bash", { command })).block, true);
		assert.equal((await session(on, { hasUI: false }).step("bash", { command })).block, true);
	},
	async "without oops, pi carries on and says so once"() {
		const broken = join(root, "broken.ts");
		writeFileSync(broken, readFileSync(extension, "utf8").replace(/^const OOPS = .*$/m, `const OOPS = ${JSON.stringify(join(root, "not-here"))};`));
		const s = session(await load(broken));
		for (let i = 0; i < 2; i++) assert.equal(await s.step("write", { path: "x" }), undefined);
		assert.equal(s.said.length, 1);
		assert.match(s.said[0], /NOT being backed up/);
	},
	async "strange input never stops a tool"() {
		const s = session(on);
		for (const input of [undefined, { path: 5 }, { path: "file://%" }, { path: "a\0b" }]) assert.equal(await s.step("write", input), undefined);
		assert.equal(await s.step("read", { path: "x" }), undefined);
	},
};
for (const [name, check] of Object.entries(checks)) {
	try {
		await check();
		console.log("ok   " + name);
	} catch (err) {
		console.log("FAIL " + name + "\n" + err.stack);
		process.exitCode = 1;
	}
}
