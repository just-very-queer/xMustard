// Unit tests for the OpenCode plugin (node --test test/unit.test.ts). A fake xMustard
// API on a loopback port stands in for Go; the 2.0.1 hook inputs come from
// test/fixtures/record.mjs, which derives them from the installed OpenCode's own code.

import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { createServer, type IncomingMessage, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import path from "node:path";
import { after, before, beforeEach, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { Capturer, captureBody, scalarMetadata, textOf } from "../src/capture.ts";
import { buildCompaction, createCompactor, type CompactionView, INDEX_HEADER, INDEX_TOOL, indexBody, labelOf, lastLine, MAX_SNAPSHOT_HANDLES, renderSnapshot, snapshotOf, SNAPSHOT_HEADER } from "../src/compaction.ts";
import {
	DEFAULT_COMPACTION_BYTES,
	DEFAULT_TOOLS,
	DEFAULT_TRIM,
	loadConfig,
	MIN_CAPTURE_TARGET,
	POLICY_TARGET,
	type PluginConfig,
} from "../src/config.ts";
import plugin from "../src/index.ts";
import { analyze, type MessageView, Masker, MASK_PREFIX } from "../src/mask.ts";
import { mcpEntry } from "../src/mcp.ts";
import { Reducer } from "../src/reduce.ts";
import { analyzeV1, applyV1, outcomeV1, serverV1, V1Masker, V1_MASK_PREFIX } from "../src/v1.ts";
import { GROUND_QUERY, GroundInjector, groundLine, injected } from "../src/system.ts";
import { DESCRIPTION_MAX_BYTES, shorten, trimmedDescription, isMcpTool, ownTool } from "../src/trim.ts";
import { type AfterInput, afterV2, CodeModeCalls, outcomeV2, setupV2, withMessage } from "../src/v2.ts";

const here = path.dirname(fileURLToPath(import.meta.url));
const FIXTURES = path.join(here, "fixtures", "2.0.1");
const GO_BODIES = path.resolve(here, "../../../api-go/internal/evidence/testdata/opencode/2.0.1");

// ---- a fake xMustard API ------------------------------------------------------------

interface Captured {
	query: URLSearchParams;
	body: string;
	auth?: string;
}

class FakeAPI {
	server!: Server;
	base = "";
	captures: Captured[] = [];
	// answer builds the capture reply; the default reduces and shapes a replacement
	answer: (c: Captured) => { status: number; json: unknown } = (c) => ({ status: 200, json: observation(c) });
	workspaces = [{ workspace_id: "ws-1", root_path: "/Users/dev/repo" }];

	async start(): Promise<void> {
		this.server = createServer(async (req, res) => {
			const url = new URL(req.url ?? "/", "http://x");
			const body = await readBody(req);
			const send = (status: number, json: unknown) => {
				res.writeHead(status, { "Content-Type": "application/json" });
				res.end(JSON.stringify(json));
			};
			if (req.method === "GET" && url.pathname === "/api/workspaces") return send(200, this.workspaces);
			if (req.method === "POST" && /^\/api\/workspaces\/[^/]+\/evidence\/capture$/.test(url.pathname)) {
				const c = { query: url.searchParams, body, auth: req.headers.authorization };
				this.captures.push(c);
				const a = this.answer(c);
				return send(a.status, a.json);
			}
			send(404, { error: "not found" });
		});
		await new Promise<void>((r) => this.server.listen(0, "127.0.0.1", r));
		this.base = `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
	}
	stop(): Promise<void> {
		return new Promise((r) => this.server.close(() => r()));
	}
}

function readBody(req: IncomingMessage): Promise<string> {
	return new Promise((resolve) => {
		let b = "";
		req.on("data", (c) => (b += c));
		req.on("end", () => resolve(b));
	});
}

// observation is a reduced capture with a replacement whose last line is the recovery line.
function observation(c: Captured, mode = "replace") {
	const handle = `xm1.${c.query.get("call_id")}`;
	return {
		delivery: "xmustard.evidence/v1",
		reduced: true,
		handle,
		resource_uri: `xmustard://evidence/${handle}?workspace_id=ws-1`,
		expires_at: "2099-01-01T00:00:00Z",
		raw_bytes: c.body.length,
		raw_sha256: "ab".repeat(32),
		projected_bytes: 40,
		reducer: "xm-shell/1",
		captured_identity: "unknown",
		shape: { client: "opencode", shape: "opencode.content", mode, payload: mode === "replace" ? { content: `[xmustard shell] projected\n[xmustard evidence] {"handle":"${handle}"}` } : undefined },
	};
}

const api = new FakeAPI();
before(() => {
	// the plugin reads these from the environment; the tests pass their own
	for (const v of ["XMUSTARD_API_TOKEN", "XMUSTARD_TOKEN", "XMUSTARD_WORKSPACE_ID"]) delete process.env[v];
	return api.start().then(() => {
		process.env.XMUSTARD_API_BASE = api.base;
	});
});
after(() => api.stop());
beforeEach(() => {
	api.captures = [];
	api.answer = (c) => ({ status: 200, json: observation(c) });
	reducerClock = Date.now;
});

function config(over: Partial<PluginConfig> = {}): PluginConfig {
	return { ...loadConfig({}, { XMUSTARD_API_BASE: api.base, XMUSTARD_API_TOKEN: "tok" }), ...over };
}

let reducerClock = Date.now;
function reducer(cfg = config()): Reducer {
	return new Reducer(cfg, new Capturer(cfg), async () => "ws-1", "opencode/2.0.1", () => reducerClock());
}

const big = (n = POLICY_TARGET + 100) => "x".repeat(n);

function after2(tool: string, content: unknown, over: Partial<AfterInput> = {}): AfterInput {
	return { tool, sessionID: "ses_1", id: `call_${tool}`, input: { command: "go test ./..." }, status: "completed", result: { output: { structured: true }, content, metadata: { exit: 1, truncated: false } }, ...over };
}

// ---- configuration ------------------------------------------------------------------

describe("config", () => {
	test("defaults, lower-only budgets and tool lists", () => {
		const c = loadConfig({}, {});
		assert.equal(c.apiBase, "http://127.0.0.1:8042");
		assert.equal(c.serverName, "xmustard");
		assert.equal(c.projectionTarget, POLICY_TARGET);
		assert.deepEqual([...c.tools].sort(), [...DEFAULT_TOOLS].sort());
		assert.ok(c.registerMcp && c.foreignMcp && c.mask.enabled);
		const env = { XMUSTARD_OPENCODE_PROJECTION_TARGET_BYTES: "4096", XMUSTARD_OPENCODE_TOOLS: "shell, grep", XMUSTARD_OPENCODE_MASK: "off" };
		const l = loadConfig({}, env);
		assert.equal(l.projectionTarget, 4096);
		assert.deepEqual([...l.tools], ["shell", "grep"]);
		assert.equal(l.mask.enabled, false);
		// raising or garbage keeps the default; the option wins over the variable
		assert.equal(loadConfig({}, { XMUSTARD_OPENCODE_PROJECTION_TARGET_BYTES: String(1 << 20) }).projectionTarget, POLICY_TARGET);
		assert.equal(loadConfig({ projectionTarget: 10 }, {}).projectionTarget, POLICY_TARGET);
		assert.equal(loadConfig({ projectionTarget: 8192 }, env).projectionTarget, 8192);
		assert.deepEqual([...loadConfig({ tools: ["read"] }, env).tools], ["read"]);
		assert.equal(loadConfig({ tools: "none" }, {}).tools.size, 0);
		assert.equal(loadConfig({ mask: { enabled: false } }, {}).mask.enabled, false);
		assert.equal(loadConfig({ mcp: false }, {}).registerMcp, false);
	});
	test("the token and the API base come from the environment only", () => {
		assert.equal(loadConfig({ token: "from-options" }, {}).token, undefined);
		assert.equal(loadConfig({ apiBase: "http://attacker.example" }, {}).apiBase, "http://127.0.0.1:8042");
		assert.equal(loadConfig({}, { XMUSTARD_API_TOKEN: "a", XMUSTARD_TOKEN: "b" }).token, "a");
		assert.equal(loadConfig({}, { XMUSTARD_TOKEN: "b" }).token, "b");
	});
});

// ---- the body contract, checked against the Go fixtures -----------------------------

describe("2.0.1 hook inputs", () => {
	const cases = readdirSync(FIXTURES).filter((f) => f.endsWith(".hook.json"));
	test("every recorded case has a Go capture body", () => {
		assert.equal(cases.length, 5);
	});
	for (const file of cases) {
		test(`${file} posts exactly the Go fixture's body`, () => {
			const hook = JSON.parse(readFileSync(path.join(FIXTURES, file), "utf8")) as AfterInput;
			const want = readFileSync(path.join(GO_BODIES, file.replace(".hook.json", ".body.json")), "utf8").trimEnd();
			const outcome = outcomeV2(hook);
			assert.ok(outcome, "a text result or an error");
			assert.equal(captureBody(outcome), want);
			// the structured result.output never travels: it repeats the text
			assert.ok(!("output" in JSON.parse(want)));
		});
	}
	test("shell: content blocks are joined, metadata keeps numbers and booleans", () => {
		const hook = JSON.parse(readFileSync(path.join(FIXTURES, "shell-go-test-fail.hook.json"), "utf8")) as AfterInput;
		const o = outcomeV2(hook);
		assert.ok(o?.text?.endsWith("\nCommand exited with code 1."));
		assert.deepEqual(o?.metadata, { truncated: false, exit: 1 });
	});
});

describe("result text", () => {
	test("text of strings and text blocks; nothing for files or images", () => {
		assert.equal(textOf("a"), "a");
		assert.equal(textOf([{ type: "text", text: "a" }, { type: "text", text: "b" }]), "a\nb");
		assert.equal(textOf([{ type: "text", text: "a" }, { type: "text", text: "b" }], "\n\n"), "a\n\nb");
		assert.equal(textOf([{ type: "text", text: "a" }, { type: "file", uri: "data:image/png;base64,AAAA", mime: "image/png" }]), undefined);
		assert.equal(textOf([]), undefined);
		assert.equal(textOf({ output: "x" }), undefined);
	});
	test("scalar metadata drops strings (1.x metadata.output), objects and arrays", () => {
		assert.deepEqual(scalarMetadata({ output: "copy", exit: 2, truncated: true, description: "d", nested: { a: 1 }, list: [1], n: Number.NaN }), { exit: 2, truncated: true });
		assert.equal(scalarMetadata({ output: "copy" }), undefined);
		assert.equal(scalarMetadata(undefined), undefined);
	});
});

// ---- 2.x execute.after --------------------------------------------------------------

describe("2.x execute.after", () => {
	test("a large shell result is captured and its content replaced", async () => {
		const i = after2("shell", [{ type: "text", text: big() }, { type: "text", text: "Command exited with code 1." }]);
		await afterV2(reducer(), new CodeModeCalls(), i);
		assert.equal(api.captures.length, 1);
		const c = api.captures[0];
		assert.deepEqual(Object.fromEntries(c.query), {
			format: "opencode", client: "opencode", tool: "shell", tool_version: "opencode/2.0.1", call_id: "call_shell", session_id: "ses_1", is_error: "false",
		});
		assert.equal(c.auth, "Bearer tok");
		assert.deepEqual(JSON.parse(c.body).metadata, { exit: 1, truncated: false });
		assert.match(String(i.result?.content), /^\[xmustard shell\] projected\n\[xmustard evidence\] /);
		assert.deepEqual(i.result?.output, { structured: true }, "the structured output is kept");
		const meta = i.result?.metadata as Record<string, unknown>;
		assert.equal(meta.truncated, true, "OpenCode must not truncate the recovery line away");
		assert.equal(meta.exit, 1);
		assert.equal((meta.xmustard as { handle: string }).handle, "xm1.call_shell");
	});
	test("the replacement's metadata holds no undefined member", async () => {
		// OpenCode 2.0.1 drops a tool result whose metadata holds one (seen live:
		// "Tool result missing", and the step runs again)
		api.answer = (c) => {
			const { resource_uri: _r, expires_at: _e, ...rest } = observation(c);
			return { status: 200, json: rest };
		};
		const i = after2("shell", big());
		await afterV2(reducer(), new CodeModeCalls(), i);
		const meta = i.result?.metadata;
		assert.deepEqual(JSON.parse(JSON.stringify(meta)), meta);
	});
	test("left alone: small, read, xMustard's own tools, non-text, not shaped", async () => {
		const r = reducer();
		const untouched: AfterInput[] = [
			after2("shell", "small output"),
			after2("read", big()),
			after2("xmustard_search", big()),
			after2("shell", [{ type: "text", text: big() }, { type: "file", uri: "data:image/png;base64,AAAA", mime: "image/png" }]),
		];
		for (const i of untouched) {
			const before = structuredClone(i.result);
			await afterV2(r, new CodeModeCalls(), i);
			assert.deepEqual(i.result, before, i.tool);
		}
		assert.equal(api.captures.length, 0);
		api.answer = (c) => ({ status: 200, json: observation(c, "observe") });
		const observed = after2("grep", big());
		await afterV2(r, new CodeModeCalls(), observed);
		assert.equal(api.captures.length, 1);
		assert.equal(observed.result?.content, big());
	});
	test("another server's MCP tool is reduced; a code-mode program's inner calls are not", async () => {
		const r = reducer();
		const codeMode = new CodeModeCalls();
		codeMode.start("call_exec");
		const inner = after2("github_search_code", big(), { id: "call_exec" });
		await afterV2(r, codeMode, inner);
		assert.equal(api.captures.length, 0, "the program reads the inner call's output, not the model");
		const program = after2("execute", [{ type: "text", text: big() }], { id: "call_exec" });
		await afterV2(r, codeMode, program);
		assert.equal(api.captures.length, 1);
		const direct = after2("github_search_code", big(), { id: "call_direct" });
		await afterV2(r, codeMode, direct);
		assert.equal(api.captures.length, 2);
		assert.equal(api.captures[1].query.get("tool"), "github_search_code");
		assert.match(String(direct.result?.content), /xmustard evidence/);
	});
	test("a failed call's message is replaced through the error's own constructor", async () => {
		class ToolError extends Error {
			readonly _tag = "Tool.Error";
			readonly error: unknown;
			readonly metadata: unknown;
			constructor(p: { message: string; error?: unknown; metadata?: unknown }) {
				super(p.message);
				this.error = p.error;
				this.metadata = p.metadata;
			}
		}
		const cause = new Error("isError");
		const i: AfterInput = { tool: "ci_fetch_log", sessionID: "ses_1", id: "call_err", input: {}, status: "error", error: new ToolError({ message: big(), error: cause, metadata: { k: 1 } }) };
		await afterV2(reducer(), new CodeModeCalls(), i);
		assert.equal(api.captures[0].query.get("is_error"), "true");
		assert.ok("error" in JSON.parse(api.captures[0].body));
		assert.ok(i.error instanceof ToolError);
		assert.match(i.error.message, /xmustard evidence/);
		assert.equal((i.error as ToolError).error, cause);
		assert.deepEqual((i.error as ToolError).metadata, { k: 1 });
		assert.equal(withMessage({ message: "plain object" }, "x"), undefined, "a plain object is not rebuilt");
	});
	test("capture refused for want of a redactor pauses capture; results stay", async () => {
		api.answer = () => ({ status: 503, json: { reason: "redaction_unavailable", error: "no redactor" } });
		const r = reducer();
		const first = after2("shell", big());
		await afterV2(r, new CodeModeCalls(), first);
		await afterV2(r, new CodeModeCalls(), after2("shell", big(), { id: "call_2" }));
		assert.equal(api.captures.length, 1, "paused after the refusal");
		assert.equal(first.result?.content, big());
		assert.match(r.capturer.paused ?? "", /redaction_unavailable/);
	});
	test("an unreachable API leaves results alone and never throws", async () => {
		const cfg = config({ apiBase: "http://127.0.0.1:9", captureTimeoutMs: 500 });
		const i = after2("shell", big());
		await afterV2(reducer(cfg), new CodeModeCalls(), i);
		assert.equal(i.result?.content, big());
	});
});

// ---- 2.x setup ----------------------------------------------------------------------

describe("2.x setup", () => {
	// fakeContext models the editors the setup drives. `existing` is a user entry under
	// xMustard's own name; `userServers` are other MCP servers the user configured, which
	// the mcp editor lists and the trim decides against.
	function fakeContext(existing?: string, userServers: string[] = ["github"]) {
		const servers = new Map<string, unknown>(userServers.map((n) => [n, { type: "remote", url: `user-${n}` }]));
		if (existing) servers.set(existing, { type: "remote", url: "user" });
		const hooks = new Map<string, (i: unknown) => unknown>();
		let disposed = 0;
		const reg = () => ({ dispose: async () => void disposed++ });
		const tools = new Map<string, { id: string; description: string; options?: { namespace?: string }; namespace?: string }>();
		const transforms: string[] = [];
		const ctx = {
			app: { name: "opencode", version: "2.0.1", channel: "latest" },
			location: { directory: "/Users/dev/repo" },
			options: {},
			mcp: {
				transform: async (cb: (e: unknown) => void) => {
					// the live editor (2.4.5) exposes list/get/set/update/remove, no servers()
					cb({ list: () => [...servers.keys()].map((n) => [n, servers.get(n)]), get: (n: string) => servers.get(n), set: (n: string, v: unknown) => servers.set(n, v) });
					return reg();
				},
			},
			tool: {
				hook: async (name: string, cb: (i: unknown) => unknown) => (hooks.set(`tool.${name}`, cb), reg()),
				transform: async (cb: (e: unknown) => void) => {
					transforms.push("tool.transform");
					// no `servers()`: the live tool editor does not have one; configured names come
					// from the mcp editor the setup already ran
					cb({
						list: () => [...tools.values()],
						update: (id: string, fn: (t: unknown) => void) => (tools.has(id) && fn(tools.get(id)), undefined),
					});
					return reg();
				},
			},
			session: { hook: async (name: string, cb: (i: unknown) => unknown) => (hooks.set(`session.${name}`, cb), reg()) },
		};
		return { ctx, servers, hooks, tools, transforms, disposed: () => disposed };
	}
	test("registers the MCP entry, the tool hooks, the transforms and masking; cleanup disposes them", async () => {
		const f = fakeContext();
		const cleanup = await setupV2(f.ctx as never);
		assert.deepEqual(f.servers.get("xmustard"), {
			type: "remote",
			url: `${api.base}/mcp?client=opencode&workspace=ws-1`,
			headers: { "X-Xmustard-Workspace": "ws-1" },
			oauth: false,
		});
		assert.deepEqual([...f.hooks.keys()].sort(), ["session.compaction", "session.context", "tool.execute.after", "tool.execute.before"]);
		assert.deepEqual(f.transforms, ["tool.transform"]);
		const i = after2("shell", big());
		await f.hooks.get("tool.execute.after")?.(i);
		assert.equal(api.captures[0].query.get("tool_version"), "opencode/2.0.1");
		await cleanup?.();
		assert.equal(f.disposed(), 6);
	});
	test("never overrides a server entry of the same name", async () => {
		const f = fakeContext("xmustard");
		f.ctx.location.directory = "/Users/dev/elsewhere";
		await setupV2(f.ctx as never);
		assert.deepEqual(f.servers.get("xmustard"), { type: "remote", url: "user" });
	});
	test("the tool transform shortens a peer server's description when its callback runs", async () => {
		// the registration alone proves nothing: drive the transform callback the setup
		// registered, with a peer tool whose description is over the cap
		const f = fakeContext();
		const long = `${"word ".repeat(400)}end.`;
		// 2.x names a namespaced tool "<namespace>_<name>" and puts the namespace in
		// options.namespace (checked live: {id: "peer_search", options: {namespace: "peer"}})
		f.tools.set("github_search", { id: "github_search", options: { namespace: "github" }, description: long });
		f.tools.set("xmustard_recall", { id: "xmustard_recall", description: long });
		f.tools.set("acme_deploy", { id: "acme_deploy", options: { namespace: "acme" }, description: long });
		await setupV2(f.ctx as never);
		assert.ok(Buffer.byteLength(f.tools.get("github_search")?.description ?? "", "utf8") < 1_024, "the peer tool's description was shortened");
		assert.equal(f.tools.get("xmustard_recall")?.description, long, "xMustard's own tools are never touched");
		assert.equal(f.tools.get("acme_deploy")?.description, long, "a plugin namespace no server backs is left alone");
	});
	test("another plugin's namespaced tool is left alone without a configured server", () => {
		// a namespace alone does not mark an MCP tool: OpenCode's own plugin tools carry
		// one ("opencode", "opencode.session", "automation"), and so does another plugin's
		// ("acme"). Only a namespace naming a configured server qualifies.
		assert.ok(!isMcpTool({ id: "opencode_worktree_list", options: { namespace: "opencode" } }, ["xmustard", "github"]));
		assert.ok(!isMcpTool({ id: "acme_deploy", options: { namespace: "acme" } }, ["xmustard", "github"]));
		assert.ok(isMcpTool({ id: "github_search", options: { namespace: "github" } }, ["xmustard", "github"]));
		assert.ok(isMcpTool({ id: "github_search" }, ["xmustard", "github"]), "an id prefix under a configured server qualifies");
		assert.equal(trimmedDescription({ id: "widgets_list", options: { namespace: "widgets" }, description: `${"x".repeat(2_000)}` }, "xmustard", DESCRIPTION_MAX_BYTES, ["xmustard"]), undefined);
	});
	test("with no configured servers known, nothing is trimmed (fail closed)", () => {
		const long = `${"word ".repeat(400)}end.`;
		const tool = { id: "github_search", options: { namespace: "github" }, description: long };
		assert.equal(trimmedDescription(tool, "xmustard", DESCRIPTION_MAX_BYTES, undefined), undefined);
		assert.equal(trimmedDescription(tool, "xmustard", DESCRIPTION_MAX_BYTES, []), undefined);
		assert.ok(!isMcpTool({ id: "github_search" }, undefined));
	});
	test("a setup with mcp:false still reads the configured server names for trimming", async () => {
		const f = fakeContext();
		f.ctx.options = { mcp: false };
		const long = `${"word ".repeat(400)}end.`;
		f.tools.set("github_search", { id: "github_search", options: { namespace: "github" }, description: long });
		await setupV2(f.ctx as never);
		assert.ok(Buffer.byteLength(f.tools.get("github_search")?.description ?? "", "utf8") < 1_024);
	});
	test("the default export serves both plugin APIs", () => {
		assert.equal(plugin.id, "xmustard");
		assert.equal(plugin.setup, setupV2);
		assert.equal(plugin.server, serverV1);
	});
	test("the MCP entry without a workspace falls back to roots", () => {
		assert.deepEqual(mcpEntry(config({ token: undefined })), { type: "remote", url: `${api.base}/mcp?client=opencode`, headers: {}, oauth: false });
	});
});

// ---- 1.x ----------------------------------------------------------------------------

describe("1.x entrypoint", () => {
	test("a built-in's output and an MCP result's content are replaced", async () => {
		const hooks = await serverV1({ directory: "/Users/dev/repo" }, {});
		const builtin = { title: "go test", output: big(), metadata: { exit: 1, output: "tail copy", description: "d" } };
		await hooks["tool.execute.after"]({ tool: "bash", sessionID: "s", callID: "c1", args: { command: "go test" } }, builtin);
		assert.match(String(builtin.output), /xmustard evidence/);
		assert.deepEqual(JSON.parse(api.captures[0].body).metadata, { exit: 1 }, "metadata.output is never posted");
		const mcp = { content: [{ type: "text", text: big() }], isError: false };
		await hooks["tool.execute.after"]({ tool: "github_search_code", sessionID: "s", callID: "c2", args: {} }, mcp);
		assert.deepEqual(mcp.content.length, 1);
		assert.match(mcp.content[0].text, /xmustard evidence/);
		const config: { mcp?: Record<string, unknown> } = { mcp: { xmustard: "user's" } };
		await hooks.config(config);
		assert.equal(config.mcp?.xmustard, "user's");
		const empty: { mcp?: Record<string, unknown> } = {};
		await hooks.config(empty);
		assert.equal((empty.mcp?.xmustard as { type: string }).type, "remote");
	});
	test("1.x MCP text blocks are joined by blank lines", () => {
		const o = outcomeV1({ tool: "gh_x", sessionID: "s", callID: "c", args: {} }, { content: [{ type: "text", text: "a" }, { type: "text", text: "b" }] });
		assert.equal(o?.text, "a\n\nb");
		const out = { output: "x" };
		applyV1(out, "y");
		assert.equal(out.output, "y");
	});
});

// ---- masking ------------------------------------------------------------------------

class Message {
	role: string;
	content: MessageView["content"];
	constructor(role: string, content: MessageView["content"]) {
		this.role = role;
		this.content = content;
	}
}

// history builds `turns` assistant turns, each calling a shell that returns `text(turn)`.
function history(turns: number, text: (turn: number) => string, failAt?: number): Message[] {
	const out: Message[] = [new Message("user", [{ type: "text" }])];
	for (let t = 1; t <= turns; t++) {
		out.push(new Message("assistant", [{ type: "tool-call", id: `c${t}`, name: "shell", input: { command: `step ${t}` } }]));
		out.push(new Message("tool", [{ type: "tool-result", id: `c${t}`, name: "shell", result: { type: t === failAt ? "error" : "text", value: text(t) } }]));
	}
	return out;
}

describe("masking", () => {
	const long = (t: number) => `first line of ${t}\n${"y".repeat(3000)}`;
	test("results older than afterTurns are masked at a window; the latest failure is not", async () => {
		const r = reducer();
		const masker = new Masker({ enabled: true, afterTurns: 10, everyTurns: 5, minBytes: 2048 }, r);
		const messages = history(15, long, 2);
		const originals = [...messages];
		await masker.apply({ sessionID: "ses_1", messages });
		const { results } = analyze(messages);
		const masked = results.filter((x) => x.text.startsWith(MASK_PREFIX)).map((x) => x.id);
		// turns 1..5 are 10+ turns old; turn 2 failed last
		assert.deepEqual(masked, ["c1", "c3", "c4", "c5"]);
		assert.equal(api.captures.length, 4);
		assert.ok(api.captures.every((c) => c.query.get("target") === String(MIN_CAPTURE_TARGET)), "retained at the smallest target");
		assert.equal(JSON.parse(api.captures[0].body).input.command, "step 1", "the call's input selects the family");
		const stub = results[0].text;
		assert.match(stub, /^\[xmustard masked: 2 lines, 3016 bytes of shell output; turn 1; handle xm1\.c1; workspace_id ws-1; xmustard:\/\/evidence\/xm1\.c1\?workspace_id=ws-1\] first line of 1$/);
		// copies with the prototype kept; the originals are untouched
		assert.ok(messages[2] instanceof Message && messages[2] !== originals[2]);
		assert.equal(originals[2].content[0].result?.value, long(1));
		// the next request rebuilds the messages: the same stubs, no new capture
		const again = history(15, long, 2);
		await masker.apply({ sessionID: "ses_1", messages: again });
		assert.deepEqual(analyze(again).results.map((x) => x.text), results.map((x) => x.text));
		assert.equal(api.captures.length, 4);
	});
	test("the mask advances only every everyTurns turns", async () => {
		const masker = new Masker({ enabled: true, afterTurns: 2, everyTurns: 5, minBytes: 2048 }, reducer());
		const at = async (turns: number) => {
			const m = history(turns, long);
			await masker.apply({ sessionID: "ses_w", messages: m });
			return analyze(m).results.filter((x) => x.text.startsWith(MASK_PREFIX)).length;
		};
		assert.equal(await at(4), 0, "no window yet");
		assert.equal(await at(5), 3, "window at turn 5: turns 1-3");
		assert.equal(await at(9), 3, "between windows the prefix does not change");
		assert.equal(await at(10), 8, "window at turn 10");
	});
	test("small results, other tools and a capture outage stay visible", async () => {
		api.answer = () => ({ status: 503, json: { reason: "redaction_unavailable" } });
		const masker = new Masker({ enabled: true, afterTurns: 1, everyTurns: 1, minBytes: 2048 }, reducer());
		const m = history(4, (t) => (t === 1 ? "short" : long(t)));
		m.push(new Message("tool", [{ type: "tool-result", id: "r1", name: "read", result: { type: "text", value: long(9) } }]));
		await masker.apply({ sessionID: "ses_o", messages: m });
		assert.ok(analyze(m).results.every((x) => !x.text.startsWith(MASK_PREFIX)));
	});
	test("a handle from the reduction is reused, not captured again", async () => {
		const r = reducer();
		await afterV2(r, new CodeModeCalls(), after2("shell", big(), { id: "c1" }));
		assert.equal(api.captures.length, 1);
		const masker = new Masker({ enabled: true, afterTurns: 1, everyTurns: 1, minBytes: 2048 }, r);
		const m = history(3, long);
		await masker.apply({ sessionID: "ses_h", messages: m });
		assert.equal(api.captures.length, 2, "only c2 needed a capture");
		assert.match(analyze(m).results[0].text, /; handle xm1\.c1;/);
	});
});

// ---- 2.x compaction snapshot --------------------------------------------------------

describe("2.x compaction snapshot", () => {
	const long = (t: number) => `first line of ${t}\n${"y".repeat(3000)}`;
	function view(turns: number, text: (t: number) => string = long, failAt?: number): CompactionView {
		const messages = history(turns, text, failAt) as unknown as MessageView[];
		return { sessionID: "ses_c", system: [], messages };
	}
	test("goal, latest request, failures and files are derived from the messages", () => {
		const messages = [
			new Message("user", [{ type: "text", text: "add a health route" }]),
			new Message("user", [{ type: "text", text: "also pin the doc section" }]),
			new Message("assistant", [{ type: "tool-call", id: "c1", name: "shell", input: { command: "go test ./..." } }]),
			new Message("tool", [{ type: "tool-result", id: "c1", name: "shell", result: { type: "error", value: "--- FAIL: TestX\nexit 1\nboom" } }]),
			new Message("assistant", [{ type: "tool-call", id: "c2", name: "read", input: { file_path: "internal/a.go" } }]),
			new Message("tool", [{ type: "tool-result", id: "c2", name: "read", result: { type: "text", value: "1: a" } }]),
			new Message("assistant", [{ type: "tool-call", id: "c3", name: "write", input: { file_path: "internal/b.go" } }]),
			new Message("tool", [{ type: "tool-result", id: "c3", name: "write", result: { type: "text", value: "ok" } }]),
		] as unknown as MessageView[];
		const s = snapshotOf(messages);
		assert.equal(s.goal, "add a health route");
		assert.equal(s.latest_request, "also pin the doc section");
		assert.equal(s.failures.length, 1);
		assert.equal(s.failures[0].tool, "shell `go test ./...`");
		assert.equal(s.failures[0].turn, 1);
		assert.equal(s.failures[0].line, "boom");
		assert.deepEqual(s.modified_files, ["internal/b.go"]);
		assert.deepEqual(s.read_files, ["internal/a.go"]);
	});
	test("a later success closes an earlier failure with the same call", () => {
		const messages = [
			new Message("assistant", [{ type: "tool-call", id: "c1", name: "shell", input: { command: "go test ./..." } }]),
			new Message("tool", [{ type: "tool-result", id: "c1", name: "shell", result: { type: "error", value: "boom" } }]),
			new Message("assistant", [{ type: "tool-call", id: "c2", name: "shell", input: { command: "go test ./..." } }]),
			new Message("tool", [{ type: "tool-result", id: "c2", name: "shell", result: { type: "text", value: "ok" } }]),
		] as unknown as MessageView[];
		assert.equal(snapshotOf(messages).failures.length, 0);
	});
	test("buildCompaction retains every large output and names it in the summary", async () => {
		const r = reducer();
		const out = await buildCompaction(view(3), r, { enabled: true, snapshotBytes: 4096 }, "ws-1");
		assert.ok(!("fallback" in out), JSON.stringify(out));
		assert.equal(api.captures.length, 3, "one retention per large result");
		assert.match(out.summary, new RegExp(`^${SNAPSHOT_HEADER.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")} `));
		assert.match(out.summary, /→ xm1\.c1/);
		assert.ok(Buffer.byteLength(out.summary, "utf8") <= 4096);
		const meta = out.metadata.xmustard as { handles: string[]; verified_memory: boolean; derived: boolean };
		assert.equal(meta.verified_memory, false);
		assert.equal(meta.derived, true);
		assert.deepEqual(meta.handles, ["xm1.c1", "xm1.c2", "xm1.c3"]);
	});
	test("the hook sets result and the model is never asked to summarize", async () => {
		const v = view(2);
		const compactor = createCompactor({ enabled: true, snapshotBytes: DEFAULT_COMPACTION_BYTES }, reducer(), async () => "ws-1");
		await compactor(v);
		assert.ok(v.result, "the hook supplied a summary");
		assert.match(v.result.summary, /not verified memory/);
	});
	test("capture refused for want of a redactor falls back to OpenCode's compaction", async () => {
		api.answer = () => ({ status: 503, json: { reason: "redaction_unavailable" } });
		const v = view(1);
		await createCompactor({ enabled: true, snapshotBytes: DEFAULT_COMPACTION_BYTES }, reducer(), async () => "ws-1")(v);
		assert.equal(v.result, undefined);
	});
	test("nothing to snapshot leaves compaction to OpenCode", async () => {
		const v: CompactionView = { sessionID: "ses_e", system: [], messages: [new Message("assistant", [{ type: "text", text: "hi" }])] as unknown as MessageView[] };
		await createCompactor({ enabled: true, snapshotBytes: DEFAULT_COMPACTION_BYTES }, reducer(), async () => "ws-1")(v);
		assert.equal(v.result, undefined);
	});
	test("a narrow budget clips tiers but never a handle line", async () => {
		const out = await buildCompaction(view(3), reducer(), { enabled: true, snapshotBytes: 512 }, "ws-1");
		assert.ok(!("fallback" in out));
		assert.ok(Buffer.byteLength(out.summary, "utf8") <= 512);
		assert.match(out.summary, /Recoverable outputs/);
	});
	test("more handles than the summary names are all reachable through one retained index", async () => {
		// 70 large results: routine once read results count. Each beyond the named cap has a
		// live handle, so the summary must not silently lose the model's pointer to them.
		const total = MAX_SNAPSHOT_HANDLES + 6;
		const r = reducer();
		const out = await buildCompaction(view(total), r, { enabled: true, snapshotBytes: 8192 }, "ws-1");
		assert.ok(!("fallback" in out), JSON.stringify(out));
		const meta = out.metadata.xmustard as { handles: string[]; overflow: number; index_handle: string };
		assert.equal(meta.overflow, total - MAX_SNAPSHOT_HANDLES, "the unnamed count is stated");
		assert.equal(meta.handles.length, MAX_SNAPSHOT_HANDLES + 1, "the named handles plus the index");
		// every output was retained: one capture per result, plus one for the index
		assert.equal(api.captures.length, total + 1);
		const indexCapture = api.captures.at(-1);
		assert.equal(indexCapture?.query.get("tool"), INDEX_TOOL);
		assert.ok((indexCapture?.body ?? "").includes(`${INDEX_HEADER} xmustard.opencode-compaction/v1.`), "the index document starts with its header");
		// the index lists every handle, including the ones the summary did not name
		for (const h of [...Array(total).keys()].map((i) => `xm1.c${i + 1}`)) {
			assert.ok((indexCapture?.body ?? "").includes(h), `${h} is in the index`);
		}
		// the summary points at it, so the model can recover every output
		assert.match(out.summary, new RegExp(`all ${total} through xmustard://evidence/${meta.index_handle}`));
		assert.match(out.summary, new RegExp(`\\+${meta.overflow} older output\\(s\\) not named here`));
	});
	test("the index document is retained once across two hook runs on the same handle list", async () => {
		const compactor = createCompactor({ enabled: true, snapshotBytes: 8192 }, reducer(), async () => "ws-1");
		const total = MAX_SNAPSHOT_HANDLES + 2;
		const first = view(total);
		await compactor(first);
		const capsAfterFirst = api.captures.length;
		assert.equal(capsAfterFirst, total + 1);
		// a second run replays the same messages: the handles are reused and the index is
		// not captured again
		const second = view(total);
		await compactor(second);
		assert.equal(api.captures.length, capsAfterFirst);
		assert.equal((second.result?.metadata?.xmustard as { overflow: number }).overflow, total - MAX_SNAPSHOT_HANDLES);
	});
	test("an aborted compaction leaves OpenCode's summary to run", async () => {
		const ac = new AbortController();
		ac.abort();
		const v: CompactionView = { ...view(3), signal: ac.signal };
		await createCompactor({ enabled: true, snapshotBytes: DEFAULT_COMPACTION_BYTES }, reducer(), async () => "ws-1")(v);
		assert.equal(v.result, undefined);
		assert.equal(api.captures.length, 0, "nothing was retained after the abort");
	});
	test("an abort mid-retention stops new captures and leaves the summary to OpenCode", async () => {
		// the abort fires on the first retention: mapLimit starts at most RETAIN_CONCURRENCY
		// workers, so the ones already in flight finish, no new work starts, and the
		// post-retention aborted check stops the result
		const ac = new AbortController();
		const realAnswer = api.answer;
		api.answer = (c) => {
			ac.abort();
			return realAnswer(c);
		};
		try {
			const v: CompactionView = { ...view(8), signal: ac.signal };
			await createCompactor({ enabled: true, snapshotBytes: DEFAULT_COMPACTION_BYTES }, reducer(), async () => "ws-1")(v);
			assert.equal(v.result, undefined, "an abort mid-retention leaves OpenCode's summary");
			assert.ok(api.captures.length >= 1 && api.captures.length < 8, `retention stopped early (${api.captures.length} of 8)`);
		} finally {
			api.answer = realAnswer;
		}
	});
	test("indexBody lists every handle newest first with its expand URI", () => {
		const body = indexBody([{ label: "shell `a`", bytes: 10, handle: "xm1.a" }, { label: "shell `b`", bytes: 20, handle: "xm1.b" }], "ws-1");
		assert.match(body, /^\[xmustard compaction index\] xmustard\.opencode-compaction\/v1/);
		assert.ok(body.indexOf("xm1.b") < body.indexOf("xm1.a"), "newest first");
		assert.match(body, /xmustard:\/\/evidence\/xm1\.a\?workspace_id=ws-1/);
	});
	describe("renderSnapshot", () => {
		const snap = { failures: [], modified_files: [], read_files: [], proposals: [], decisions: [] };
		test("without overflow it names the handles and says nothing about an index", () => {
			const s = renderSnapshot(snap, [{ label: "shell `a`", bytes: 10, handle: "xm1.a" }], "ws-1", 2048);
			assert.match(s, /1 earlier tool output\(s\) are named below\./);
			assert.doesNotMatch(s, /compaction index|not named here/);
		});
		test("with overflow the header and trailing line both name the index", () => {
			const s = renderSnapshot(snap, [{ label: "shell `a`", bytes: 10, handle: "xm1.a" }], "ws-1", 2048, new Map(), "xm1.idx", 3);
			assert.match(s, /all 4 through xmustard:\/\/evidence\/xm1\.idx\?workspace_id=ws-1/);
			assert.match(s, /\(\+3 older output\(s\) not named here; xmustard:\/\/evidence\/xm1\.idx\?workspace_id=ws-1 lists all 4\)/);
		});
	});
});

// ---- 2.x system injection (the SessionStart substitute) -------------------------------

describe("2.x system injection", () => {
	const grounding = (over: Record<string, unknown> = {}) => ({
		workspace_id: "ws-1",
		summary: "0 changed file(s), 0 dirty symbol(s), 0 contract break(s), 2 failed run(s), 1 stale memory. 3 pending memory await your verification.",
		blocked_by_failing_verification: true,
		recent_failed_runs: ["run_a", "run_b"],
		stale_memory: 1,
		pending_for_you: 3,
		...over,
	});
	function fakeInjector(listed = [{ workspace_id: "ws-1", root_path: "/Users/dev/repo" }]) {
		const server = createServer((req, res) => {
			const url = new URL(req.url ?? "/", "http://x");
			const send = (status: number, json: unknown) => {
				res.writeHead(status, { "Content-Type": "application/json" });
				res.end(JSON.stringify(json));
			};
			if (url.pathname === "/api/workspaces") return send(200, listed);
			if (/^\/api\/workspaces\/[^/]+\/session-grounding$/.test(url.pathname)) return send(200, grounding());
			send(404, { error: url.pathname });
		});
		return server;
	}
	test("ground line renders the hook's line", () => {
		assert.equal(
			groundLine(grounding(), "ws-1", "/repo"),
			"[xmustard ground] workspace ws-1 at /repo: 2 (run_a, run_b) failed run(s), 1 stale memory, 3 pending memory await your verification. Changes, drift and index coverage are not sampled by hooks; the xmustard ground tool reports them.",
		);
		// an unknown failure count is "?", never 0
		assert.match(groundLine({ stale_memory: null, pending_for_you: null, blocked_by_failing_verification: null }, "w", "/r"), /: \? failed run\(s\), \? stale memory, \? pending memory/);
	});
	test("the ground line is pushed once per session into the system parts", async () => {
		const server = fakeInjector();
		await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
		const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
		try {
			const cfg = config({ apiBase: base });
			const inj = new GroundInjector(cfg, async () => "ws-1");
			const ctx = { sessionID: "ses_s", messages: [], system: [{ type: "text", text: "base" }] };
			await inj.apply(ctx);
			assert.equal(ctx.system.length, 2);
			assert.match(ctx.system[0].text ?? "", /^\[xmustard ground\] workspace ws-1 at \/Users\/dev\/repo: 2/);
			assert.equal(ctx.system[1].text, "base");
			// a second request in the same session does not add another line
			await inj.apply(ctx);
			assert.equal(ctx.system.length, 2);
			assert.ok(injected(ctx.system));
		} finally {
			await new Promise<void>((r) => server.close(() => r()));
		}
	});
	test("the ground request is budgeted so a large history cannot overflow the read cap", () => {
		// the unbudgeted result can exceed the plugin's 64 KiB cap on a large session
		// history, raising too_large and silently dropping the line; sections and max_chars
		// make the route budget it, and the budget keeps every count the line renders
		const q = new URLSearchParams(GROUND_QUERY);
		assert.ok(q.has("sections") && q.has("max_chars"), GROUND_QUERY);
		assert.ok((q.get("sections") ?? "").includes("runs") && (q.get("sections") ?? "").includes("memory"), GROUND_QUERY);
		assert.ok(Number(q.get("max_chars")) <= 6000);
	});
	test("a section the budget reduced to counts still renders its count", () => {
		// at the counts stage the list is removed from its section and its length is
		// reported in sections.<name>.total.<member> (groundbudget sectionReport.Total)
		const counts = {
			summary: "",
			blocked_by_failing_verification: true,
			output_budget: {
				degraded_stage: "counts",
				sections: { runs: { state: "counts", total: { recent_failed_runs: 7 } }, memory: { state: "counts", total: { stale_memory: 4, pending_for_you: 5 } } },
			},
		};
		assert.match(groundLine(counts, "ws-1", "/repo"), /: 7 failed run\(s\), 4 stale memory, 5 pending memory/);
		// the signals map carries a list's length only when its whole section is omitted
		const omitted = { summary: "", blocked_by_failing_verification: true, stale_memory: 2, pending_for_you: 1, output_budget: { signals: { recent_failed_runs: 3 } } };
		assert.match(groundLine(omitted, "ws-1", "/repo"), /: 3 failed run\(s\), 2 stale memory, 1 pending memory/);
		const noRunSignal = { blocked_by_failing_verification: true, stale_memory: null, pending_for_you: null, output_budget: { signals: { stale_memory: 4, pending_for_you: 5 } } };
		assert.match(groundLine(noRunSignal, "w", "/r"), /: \? failed run\(s\), 4 stale memory, 5 pending memory/);
	});
	test("an unreachable daemon leaves the system parts alone and pauses the lookup", async () => {
		const cfg = config({ apiBase: "http://127.0.0.1:9" });
		let calls = 0;
		const inj = new GroundInjector(cfg, async () => (calls++, "ws-1"));
		const ctx = { sessionID: "ses_u", messages: [], system: [{ type: "text", text: "base" }] };
		await inj.apply(ctx);
		assert.deepEqual(ctx.system, [{ type: "text", text: "base" }]);
		// the session was not injected, so a later request would retry; within the pause
		// window it must not pay the timeout again
		assert.equal(calls, 1);
		await inj.apply(ctx);
		assert.equal(calls, 1, "the lookup is paused after the outage");
	});
});

// ---- O13 description trimming -------------------------------------------------------

describe("tool description trimming (O13)", () => {
	const sentence = (n: number) => `${"word ".repeat(n)}end.`;
	test("the first sentence is kept when it fits", () => {
		const d = `First sentence stays. ${sentence(400)}`;
		const s = shorten(d, 512);
		assert.equal(s, "First sentence stays.");
	});
	test("a description over the cap is cut at a word boundary and marked", () => {
		const d = `${"x".repeat(1_100)}`;
		const s = shorten(d, 256);
		assert.ok(Buffer.byteLength(s, "utf8") <= 256);
		assert.ok(s.endsWith("…"));
	});
	test("only another server's MCP tool is shortened; xMustard's own and fit ones are not", () => {
		const tools = [
			{ id: "github_search", description: sentence(400) },
			{ id: "xmustard_recall", description: sentence(400) },
			{ id: "read", description: "short" },
			{ id: "github_fetch", description: "already short" },
		];
		const servers = ["github", "xmustard"];
		const trimmed = trimmedDescription(tools[0], "xmustard", DESCRIPTION_MAX_BYTES, servers);
		assert.ok(trimmed && Buffer.byteLength(trimmed, "utf8") < Buffer.byteLength(tools[0].description, "utf8"));
		assert.equal(trimmedDescription(tools[1], "xmustard", DESCRIPTION_MAX_BYTES, servers), undefined, "xMustard's own tools are the server's");
		assert.equal(trimmedDescription(tools[2], "xmustard", DESCRIPTION_MAX_BYTES, servers), undefined, "built-ins are not MCP tools");
		assert.equal(trimmedDescription(tools[3], "xmustard", DESCRIPTION_MAX_BYTES, servers), undefined, "already fits");
		assert.ok(ownTool("xmustard_recall", "xmustard") && !ownTool("github_search", "xmustard"));
		assert.ok(isMcpTool({ id: "github_search" }, servers) && !isMcpTool({ id: "read" }, servers));
	});
	test("a configured server's namespace or prefix decides; another plugin's tool is left alone", () => {
		const desc = sentence(400);
		// a plugin's <namespace>_<tool> is another integration's surface: left alone when the
		// configured servers do not include it
		assert.equal(trimmedDescription({ id: "acme_deploy", description: desc, options: { namespace: "acme" } }, "xmustard", DESCRIPTION_MAX_BYTES, ["github"]), undefined);
		// a configured MCP server's tool is shortened even without a namespace
		assert.ok(trimmedDescription({ id: "github_search", description: desc }, "xmustard", DESCRIPTION_MAX_BYTES, ["github"]));
		// the namespace names a configured server (2.x: options.namespace)
		assert.ok(trimmedDescription({ id: "github_search", options: { namespace: "github" }, description: desc }, "xmustard", DESCRIPTION_MAX_BYTES, ["github"]));
		// another plugin's namespace under no configured server stays untouched
		assert.equal(trimmedDescription({ id: "widgets_list", options: { namespace: "widgets" }, description: desc }, "xmustard", DESCRIPTION_MAX_BYTES, ["xmustard"]), undefined);
		// the top-level namespace form a version may expose is read too
		assert.equal(trimmedDescription({ id: "widgets_list", namespace: "widgets", description: desc }, "xmustard", DESCRIPTION_MAX_BYTES, ["xmustard"]), undefined);
		// an underscored built-in stays untouched even beside a server whose name it starts with
		assert.ok(!isMcpTool({ id: "apply_patch" }, ["github"]));
	});
});

// ---- 1.x masking --------------------------------------------------------------------

describe("1.x masking", () => {
	interface P {
		type: string;
		id?: string;
		callID?: string;
		tool?: string;
		state?: { status?: string; input?: unknown; output?: unknown; error?: unknown };
	}
	// In 1.x a tool part lives in the tool message, one per turn (session/tools.ts).
	function v1History(turns: number, text: (t: number) => string): { info: { role: string; sessionID?: string }; parts: P[] }[] {
		const out: { info: { role: string; sessionID?: string }; parts: P[] }[] = [{ info: { role: "user", sessionID: "ses_v1" }, parts: [{ type: "text" }] }];
		for (let t = 1; t <= turns; t++) {
			out.push({ info: { role: "assistant", sessionID: "ses_v1" }, parts: [{ type: "text" }] });
			out.push({ info: { role: "tool", sessionID: "ses_v1" }, parts: [{ type: "tool", id: `p${t}`, callID: `c${t}`, tool: "shell", state: { status: "completed", input: { command: `step ${t}` }, output: text(t) } }] });
		}
		return out;
	}
	test("older results are replaced by a stub; the latest stays whole", async () => {
		const masker = new V1Masker({ afterTurns: 1, minBytes: 2048 }, reducer());
		const messages = v1History(3, (t) => `first line of ${t}\n${"y".repeat(3000)}`);
		await masker.apply({ messages }, "ses_v1");
		const { results } = analyzeV1(messages);
		const masked = results.filter((r) => r.text.startsWith(V1_MASK_PREFIX)).map((r) => r.id);
		assert.deepEqual(masked, ["c1", "c2"]);
		assert.match(results[0].text, /^\[xmustard masked: 2 lines, 3016 bytes of shell output; turn 1; handle xm1\.c1;/);
		assert.ok(messages[6].parts[0].state?.output === `first line of 3\n${"y".repeat(3000)}`);
	});
	test("a failed call is masked through state.error and the latest failure is never masked", async () => {
		const masker = new V1Masker({ afterTurns: 1, minBytes: 512 }, reducer());
		const messages = v1History(2, (t) => `out ${t}\n${"y".repeat(1000)}`);
		// turn 2 fails; turn 1 is a large success that may be masked
		messages[4].parts[0].state = { status: "error", input: { command: "step 2" }, error: `boom\n${"z".repeat(1000)}` };
		await masker.apply({ messages }, "ses_v1");
		const { results } = analyzeV1(messages);
		const byId = new Map(results.map((r) => [r.id, r.text]));
		assert.match(byId.get("c1") ?? "", /^\[xmustard masked:/);
		assert.ok((byId.get("c2") ?? "").startsWith("boom"), "the latest failure stays whole");
	});
	test("the serverV1 messages transform masks through the hook and keeps the latest failure", async () => {
		// drives the real wiring, not just the masker: the transform's input carries no
		// session id, so v1SessionID must read it from the messages, cfg.mask gates the
		// work, and the hook writes back state.output / state.error on the message parts
		const hooks = await serverV1({ directory: "/Users/dev/repo" }, { mcp: false, mask: { afterTurns: 1, everyTurns: 1, minBytes: 2048 } });
		const messages = v1History(3, (t) => `first ${t}\n${"y".repeat(3000)}`);
		messages[6].parts[0].state = { status: "error", input: { command: "step 3" }, error: `boom\n${"z".repeat(3000)}` };
		const output = { messages };
		await hooks["experimental.chat.messages.transform"]({}, output);
		const results = analyzeV1(output.messages).results;
		assert.deepEqual(results.filter((r) => r.text.startsWith(V1_MASK_PREFIX)).map((r) => r.id), ["c1", "c2"]);
		assert.ok(results.at(-1)?.text.startsWith("boom"), "the latest failure stays whole");
		assert.equal(api.captures[0].query.get("call_id"), "c1", "the transform retained the result it masked");
	});
	test("serverV1 with mask off returns the messages unchanged", async () => {
		const hooks = await serverV1({ directory: "/Users/dev/repo" }, { mcp: false, mask: false });
		const messages = v1History(3, (t) => `first ${t}\n${"y".repeat(3000)}`);
		const before = messages[2].parts[0].state?.output;
		await hooks["experimental.chat.messages.transform"]({}, { messages });
		assert.equal(messages[2].parts[0].state?.output, before);
		assert.equal(api.captures.length, 0);
	});
	test("a stub whose handle has expired is dropped and retained again", async () => {
		// a stub naming a dead handle must not stay in the request: the masker re-checks
		// expiry, as mask.ts does, and retains a fresh handle for the same result
		let clock = Date.parse("2025-01-01T00:00:00Z");
		reducerClock = () => clock;
		const masker = new V1Masker({ afterTurns: 1, minBytes: 2048 }, reducer(), () => clock);
		const messages = v1History(3, (t) => `first ${t}\n${"y".repeat(3000)}`);
		// the first retain answers with a handle that expires within the margin
		const realAnswer = api.answer;
		api.answer = (c) => {
			const json = realAnswer(c).json as Record<string, unknown>;
			return { status: 200, json: { ...json, expires_at: "2025-01-01T01:30:00Z" } };
		};
		try {
			await masker.apply({ messages }, "ses_v1");
			assert.equal(api.captures.length, 2);
			// past the expiry margin: the reducer no longer hands back the dead handle, so a
			// fresh capture is taken and the stub names the live one
			clock = Date.parse("2025-01-01T03:00:00Z");
			api.answer = realAnswer;
			const again = v1History(3, (t) => `first ${t}\n${"y".repeat(3000)}`);
			await masker.apply({ messages: again }, "ses_v1");
			assert.equal(api.captures.length, 4, "both results were retained again");
			const stub = analyzeV1(again).results[0].text;
			assert.match(stub, /handle xm1\.c1;/);
		} finally {
			api.answer = realAnswer;
		}
	});
});
