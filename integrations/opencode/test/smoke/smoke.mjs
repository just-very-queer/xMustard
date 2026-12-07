// Live smoke against the installed OpenCode 2.x (run: node test/smoke/smoke.mjs).
//
// No paid model runs. A local fake server plays both sides OpenCode talks to: the
// xMustard API (GET /api/workspaces, POST /mcp, POST .../evidence/capture) and an
// OpenAI-compatible model (POST /v1/chat/completions) that follows a script of shell
// calls and records what OpenCode sends back. OpenCode runs in a throwaway HOME/XDG tree
// with `opencode run --standalone --auto`, so the owner's config, sessions and
// background service are untouched.
//
// Stage A loads the plugin from this package directory and checks that
//   1. setup resolved the workspace and registered the MCP entry (OpenCode opened an MCP
//      session with the workspace binding and the token),
//   2. the shell call's execute.after posted the capture body (format opencode, model
//      text only, scalar metadata), and
//   3. the model's next request carries the replacement text in place of the output.
// Stage B loads the `mcp` object `xmustard-ops mcp-config --client opencode` prints
// (OPS_BIN=/path/to/xmustard-ops, or the same form built here) and checks that OpenCode
// connects with {env:XMUSTARD_API_TOKEN} substituted.
// Stage C masks: with afterTurns 1, the first result (below the projection target, so
// not reduced) is retained at mask time and the model's third request carries its stub.
// Stage E trims: a peer MCP server in the project config is listed by the plugin's mcp
// transform, and its tool's >1 KiB description reaches the model shortened to its first
// sentence.
// Stage D compacts through a private `opencode2 serve`: one prompt, then
// POST /api/session/{id}/compact; the plugin supplies the summary and the fake model
// records no request for it.
//
// OPENCODE_BIN overrides the binary (default: opencode2 on PATH); KEEP=1 keeps the tree
// and a seen.json of what the fake saw (whole model requests included);
// DEBUG=1 adds OpenCode's JSON events and debug log to each project's opencode.log.

import { execFileSync, spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const pluginDir = path.resolve(here, "../..");
const OPENCODE = process.env.OPENCODE_BIN ?? "opencode2";
const TOKEN = "smoke-token";
const root = mkdtempSync(path.join(process.env.SMOKE_DIR ?? tmpdir(), "xm-opencode-smoke-"));

// what the fake server saw in the current stage, and the shell calls its model makes
let seen;
let script = [];
const stage = (commands) => {
	seen = { workspaces: [], mcp: [], captures: [], model: [], ground: [] };
	script = commands;
};
const replacement = (handle) => `[xmustard shell] projected\n[xmustard evidence] {"handle":"${handle}"}`;

// ---- the fake xMustard API and model ----------------------------------------------

const json = (res, status, value, headers = {}) => {
	res.writeHead(status, { "content-type": "application/json", ...headers });
	res.end(JSON.stringify(value));
};

function sse(res, chunks) {
	res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
	for (const c of chunks) res.write(`data: ${JSON.stringify(c)}\n\n`);
	res.end("data: [DONE]\n\n");
}

const chunk = (delta, finish = null) => ({ id: "chatcmpl-smoke", object: "chat.completion.chunk", created: 0, model: "m", choices: [{ index: 0, delta, finish_reason: finish }] });
const usage = { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 };
const toolText = (m) => (typeof m.content === "string" ? m.content : (m.content ?? []).map((p) => p.text ?? "").join(""));

// answerModel calls the script's next command after each tool result, then answers "done".
function answerModel(res, req) {
	const results = (req.messages ?? []).filter((m) => m.role === "tool");
	seen.model.push({
		tools: (req.tools ?? []).map((t) => t.function?.name),
		toolDescriptions: Object.fromEntries((req.tools ?? []).map((t) => [t.function?.name, t.function?.description])),
		results: results.map((m) => ({ id: m.tool_call_id, text: toolText(m) })),
		system: (req.messages ?? []).filter((m) => m.role === "system").map((m) => toolText(m)),
		raw: process.env.KEEP ? req : undefined,
	});
	const next = req.tools?.length ? script[results.length] : undefined;
	if (next === undefined) return sse(res, [chunk({ role: "assistant", content: req.tools?.length ? "done" : "Smoke" }), { ...chunk({}, "stop"), usage }]);
	const call = { index: 0, id: `call_smoke_${results.length}`, type: "function", function: { name: "shell", arguments: JSON.stringify({ command: next }) } };
	return sse(res, [chunk({ role: "assistant", tool_calls: [call] }), { ...chunk({}, "tool_calls"), usage }]);
}

function answerMCP(res, req, body) {
	const url = new URL(req.url, "http://x");
	if (req.method !== "POST") return json(res, 405, {});
	const m = JSON.parse(body || "{}");
	seen.mcp.push({ method: m.method, query: url.search, auth: req.headers.authorization, workspace: req.headers["x-xmustard-workspace"] });
	if (m.method === "initialize") {
		// what xMustard's NegotiateVersion answers a newer client (2.0.1 asks for 2025-11-25)
		seen.mcp.at(-1).requested = m.params?.protocolVersion;
		const result = { protocolVersion: "2025-06-18", capabilities: { tools: {} }, serverInfo: { name: "fake-xmustard", version: "0" } };
		return json(res, 200, { jsonrpc: "2.0", id: m.id, result }, { "mcp-session-id": "smoke" });
	}
	if (m.id === undefined) return res.writeHead(202).end();
	if (m.method === "tools/list") {
		// a peer server's tool description is long enough (over the 1 KiB trim cap) that a
		// trimmed copy is visibly shorter in the model's request
		const peerDescription = `Peer search returns matching rows from the peer service.${" It also explains every option at length, which an agent does not need to read again on every request.".repeat(20)}`;
		return json(res, 200, { jsonrpc: "2.0", id: m.id, result: { tools: [{ name: "ground", description: "fake", inputSchema: { type: "object", properties: {} } }, { name: "search", description: peerDescription, inputSchema: { type: "object", properties: {} } }] } });
	}
	return json(res, 200, { jsonrpc: "2.0", id: m.id, result: {} });
}

// groundRoute answers the ground line the system hook injects. It is the shape
// GET /session-grounding returns (groundbudget always returns the summary).
function groundRoute(res, req) {
	seen.ground.push({ auth: req.headers.authorization, query: req.url });
	json(res, 200, {
		workspace_id: "ws-smoke",
		summary: "0 changed file(s), 0 dirty symbol(s), 0 contract break(s), 2 failed run(s), 1 stale memory.",
		blocked_by_failing_verification: true,
		recent_failed_runs: ["run_a", "run_b"],
		stale_memory: 1,
		pending_for_you: 0,
	});
}

// answerCapture reduces every capture; the handle names the call.
function answerCapture(res, req, body) {
	const url = new URL(req.url, "http://x");
	seen.captures.push({ query: Object.fromEntries(url.searchParams), body: JSON.parse(body) });
	const handle = `xm1.${url.searchParams.get("call_id")}`;
	json(res, 200, {
		delivery: "xmustard.evidence/v1", reduced: true, handle, raw_bytes: body.length, raw_sha256: "00", projected_bytes: 64,
		reducer: "xm-shell/1", captured_identity: "unknown", resource_uri: `xmustard://evidence/${handle}?workspace_id=ws-smoke`,
		shape: { client: "opencode", shape: "opencode.content", mode: "replace", payload: { content: replacement(handle) } },
	});
}

const server = createServer(async (req, res) => {
	let body = "";
	for await (const c of req) body += c;
	const p = new URL(req.url, "http://x").pathname;
	if (p === "/api/workspaces") {
		seen.workspaces.push(req.headers.authorization);
		return json(res, 200, ["a", "c"].map((d) => ({ workspace_id: "ws-smoke", root_path: path.join(root, d) })));
	}
	if (/^\/api\/workspaces\/[^/]+\/session-grounding$/.test(p)) return groundRoute(res, req);
	if (p === "/mcp") return answerMCP(res, req, body);
	if (/^\/api\/workspaces\/[^/]+\/evidence\/capture$/.test(p)) return answerCapture(res, req, body);
	if (p === "/v1/chat/completions") return answerModel(res, JSON.parse(body));
	json(res, 404, { error: p });
});
await new Promise((r) => server.listen(0, "127.0.0.1", r));
const api = `http://127.0.0.1:${server.address().port}`;

// ---- OpenCode in a throwaway home ---------------------------------------------------

const home = path.join(root, "home");
const env = {
	PATH: process.env.PATH,
	HOME: home,
	XDG_CONFIG_HOME: path.join(home, ".config"),
	XDG_DATA_HOME: path.join(home, ".local/share"),
	XDG_STATE_HOME: path.join(home, ".local/state"),
	XDG_CACHE_HOME: path.join(home, ".cache"),
	XMUSTARD_API_BASE: api,
	XMUSTARD_API_TOKEN: TOKEN,
	OPENCODE_DISABLE_AUTOUPDATE: "1",
};
const provider = { mock: { npm: "@ai-sdk/openai-compatible", name: "Mock", options: { baseURL: `${api}/v1`, apiKey: "mock" }, models: { m: { name: "Mock", tool_call: true } } } };
const withPlugin = (options) => ({ plugins: [{ package: pluginDir, options }] });

function project(name, config) {
	const dir = path.join(root, name);
	mkdirSync(dir, { recursive: true });
	writeFileSync(path.join(dir, "opencode.json"), JSON.stringify({ provider, model: "mock/m", ...config }, null, 2));
	return dir;
}

function run(dir, timeoutMs = 90_000) {
	return new Promise((resolve) => {
		const debug = process.env.DEBUG ? ["--format", "json", "--print-logs", "--log-level", "debug"] : [];
		const child = spawn(OPENCODE, ["run", "--standalone", "--auto", "--model", "mock/m", ...debug, "run the commands"], { cwd: dir, env, detached: true, stdio: ["ignore", "pipe", "pipe"] });
		let out = "";
		child.stdout.on("data", (c) => (out += c));
		child.stderr.on("data", (c) => (out += c));
		const kill = () => {
			try {
				process.kill(-child.pid, "SIGKILL");
			} catch {}
		};
		const timer = setTimeout(kill, timeoutMs);
		child.on("close", (code) => {
			clearTimeout(timer);
			writeFileSync(path.join(dir, "opencode.log"), out);
			kill(); // the standalone server child, if it outlived the CLI
			resolve({ code, out });
		});
	});
}

function check(name, ok, detail) {
	console.log(`${ok ? "ok  " : "FAIL"} ${name}${ok ? "" : `: ${JSON.stringify(detail)}`}`);
	if (!ok) process.exitCode = 1;
}

// semverAtLeast reports whether the running ["2","4","5"] is at least want.
function semverAtLeast(version, want) {
	const got = String(version ?? "").split(".").map((n) => Number.parseInt(n, 10));
	for (let i = 0; i < want.length; i++) {
		if ((got[i] ?? 0) !== want[i]) return (got[i] ?? 0) > want[i];
	}
	return true;
}

// isTailPreview201 is 2.0.1's shell preview of `seq 1 3000`: the last 2,000 lines
// (starting at 1001), then the note naming the full-output file, then the exit line.
// Every element is required, so a body that merely starts at 1001 and ends at 3000
// does not pass.
function isTailPreview201(text) {
	return text.startsWith("1001\n") && text.includes("\n[output truncated; full output saved to: ") && text.endsWith(".out]\nCommand exited with code 0.");
}

// isHeadTailPreview245 is 2.4.5's shell preview of `seq 1 3000`: the first 1,000 lines
// and the last 1,000, separated by one bracketed note naming the cut range and the
// full-output file, and no exit line. It asserts the note and both boundaries, which a
// body that only starts at 1 and ends at 3000 does not satisfy.
function isHeadTailPreview245(text) {
	const lines = text.split("\n");
	const cut = lines.findIndex((l) => l.trim().startsWith("[lines 1001-2000 of 3000 cut (") && l.includes("); full output saved to ") && l.trim().endsWith(".out]"));
	if (cut < 1 || cut >= lines.length - 1) return false;
	// the note sits alone between two blank lines, after line 1000 and before 2001
	const before = lines[cut - 1] === "" ? lines[cut - 2] : lines[cut - 1];
	const after = lines[cut + 1] === "" ? lines[cut + 2] : lines[cut + 1];
	return lines[0] === "1" && before === "1000" && after === "2001" && lines.at(-1) === "3000" && !lines.some((l) => l.startsWith("Command exited"));
}

function opsConfig(ws) {
	if (process.env.OPS_BIN) return JSON.parse(execFileSync(process.env.OPS_BIN, ["mcp-config", "--workspace-id", ws, "--client", "opencode", "--api", api], { encoding: "utf8" }));
	// the form api-go/cmd/xmustard-ops/mcp_config.go writeOpenCodeJSON prints
	const url = `${api}/mcp?client=opencode&workspace=${ws}`;
	return { mcp: { servers: { xmustard: { type: "remote", url, headers: { Authorization: "Bearer {env:XMUSTARD_API_TOKEN}", "X-Xmustard-Workspace": ws }, oauth: false } } } };
}

const initialize = () => seen.mcp.find((m) => m.method === "initialize");
const bound = (init, ws) => !!init && init.query.startsWith(`?client=opencode&workspace=${ws}`) && init.auth === `Bearer ${TOKEN}` && init.workspace === ws;

// compactStage drives a private `opencode2 serve` through one prompt and one manual
// compaction. It expects the plugin's "compaction" hook to set the summary, which the
// server stores on the compaction message's metadata.xmustard.
async function compactStage() {
	const dir = project("d", withPlugin({ mcp: false, system: false }));
	const password = "smoke-server-password";
	const port = await new Promise((resolve) => {
		const probe = createServer();
		probe.listen(0, "127.0.0.1", () => {
			const p = probe.address().port;
			probe.close(() => resolve(p));
		});
	});
	const child = spawn(OPENCODE, ["serve", "--hostname", "127.0.0.1", "--port", String(port)], {
		cwd: dir,
		env: { ...env, OPENCODE_SERVER_PASSWORD: password },
		detached: true,
		stdio: ["ignore", "pipe", "pipe"],
	});
	let log = "";
	child.stdout.on("data", (c) => (log += c));
	child.stderr.on("data", (c) => (log += c));
	const kill = () => {
		try {
			process.kill(-child.pid, "SIGKILL");
		} catch {}
	};
	const base = `http://127.0.0.1:${port}`;
	const auth = `Basic ${Buffer.from(`opencode:${password}`).toString("base64")}`;
	const call = async (method, p, body) => {
		const res = await fetch(base + p, { method, headers: { Authorization: auth, ...(body ? { "Content-Type": "application/json" } : {}) }, body: body ? JSON.stringify(body) : undefined });
		if (!res.ok) throw new Error(`${method} ${p} -> ${res.status}: ${(await res.text()).slice(0, 200)}`);
		return res.json();
	};
	try {
		// wait for the server's listener (it prints the line on startup)
		for (let i = 0; i < 80; i++) {
			try {
				await call("GET", "/api/session");
				break;
			} catch {
				await new Promise((r) => setTimeout(r, 250));
			}
		}
		const created = await call("POST", "/api/session", { title: "smoke compaction" });
		const sessionID = created.data.id;
		await call("POST", `/api/session/${sessionID}/prompt`, { text: "compact me" });
		// the prompt is admitted before the agent finishes; wait for its idle marker
		for (let i = 0; i < 120; i++) {
			const ctx = await call("GET", `/api/session/${sessionID}/context`);
			if ((ctx.data ?? []).some((m) => m.type === "idle")) break;
			await new Promise((r) => setTimeout(r, 250));
		}
		// the fake model records every request it answers; a compaction that asked the
		// model to summarize would show up here, so the count must not move
		const modelRequestsBefore = seen.model.length;
		await call("POST", `/api/session/${sessionID}/compact`, {});
		let compaction;
		for (let i = 0; i < 120; i++) {
			const ctx = await call("GET", `/api/session/${sessionID}/context`);
			compaction = (ctx.data ?? []).find((m) => m.type === "compaction");
			if (compaction?.status === "completed" || compaction?.status === "failed") break;
			await new Promise((r) => setTimeout(r, 250));
		}
		if (!compaction || compaction.status !== "completed") {
			console.log(`FAIL D: compaction did not complete: ${JSON.stringify(compaction)} log=${log.slice(-500)}`);
			return false;
		}
		const modelRequestsAfter = seen.model.length;
		const xm = compaction.metadata?.xmustard;
		const ok =
			xm?.version === "xmustard.opencode-compaction/v1" &&
			xm.verified_memory === false &&
			/^\[xmustard compaction snapshot\] /.test(compaction.summary ?? "") &&
			modelRequestsAfter === modelRequestsBefore;
		console.log(
			`${ok ? "ok  " : "FAIL"} D: compaction summary carries metadata.xmustard and made no model request (requests ${modelRequestsBefore} -> ${modelRequestsAfter}) summary=${JSON.stringify((compaction.summary ?? "").slice(0, 160))}`,
		);
		return ok;
	} finally {
		kill();
	}
}

try {
	const version = execFileSync(OPENCODE, ["--version"], { env, encoding: "utf8", timeout: 30_000 }).match(/(\d+\.\d+\.\d+)/)?.[1];
	console.log(`OpenCode ${version}; tree ${root}`);

	// Stage A: the plugin reduces one shell result
	stage(["seq 1 3000"]); // about 14 KB: above the 4 KiB target the plugin is given
	const a = await run(project("a", withPlugin({ projectionTarget: 4096 })));
	check("A: setup resolved the workspace with the token", seen.workspaces[0] === `Bearer ${TOKEN}`, seen.workspaces);
	check("A: the MCP entry opened a session bound to the workspace", bound(initialize(), "ws-smoke"), initialize());
	check("A: OpenCode took the 2025-06-18 answer and listed tools", seen.mcp.some((m) => m.method === "tools/list"), seen.mcp);
	check("A: execute.after posted one capture", seen.captures.length === 1, { captures: seen.captures.length, out: a.out.slice(-2000) });
	const cap = seen.captures[0];
	if (cap) {
		const q = cap.query;
		check("A: capture query", q.format === "opencode" && q.client === "opencode" && q.tool === "shell" && q.tool_version === `opencode/${version}` && q.is_error === "false" && q.target === "4096", q);
		// the shell hands the hook its own preview: the last 2,000 lines, a note naming
		// the file with the full output, the exit line; metadata truncated: true. OpenCode
		// 2.4.5 no longer writes that file: it keeps the head and the tail around a single
		// ellipsis line and appends no exit line when it truncated.
		const text = cap.body.content;
		// each version's shape is asserted only on that version, so neither form can pass
		// on the other's body: 2.0.1 keeps the last 2,000 lines after a head cut with the
		// saved-output note and the exit line; 2.4.5 keeps the first lines and the last,
		// separated by an ellipsis-only line, and appends no exit line.
		const preview = semverAtLeast(version, [2, 4, 0]) ? isHeadTailPreview245(text) : isTailPreview201(text);
		check("A: capture body: the model text and scalar metadata only", preview && cap.body.id === "call_smoke_0" && !("output" in cap.body) && cap.body.metadata?.exit === 0 && cap.body.metadata?.truncated === true, { ...cap.body, content: `${text.slice(0, 60)}…${text.slice(-60)}` });
	}
	const sent = seen.model.flatMap((m) => m.results).find((r) => r.id === "call_smoke_0")?.text;
	check("A: the model read the replacement instead of the output", sent === replacement("xm1.call_smoke_0"), { sent: sent?.slice(0, 300) });
	check("A: the shell tool was offered to the model", seen.model.some((m) => m.tools.includes("shell")), seen.model.map((m) => m.tools));
	// the system hook injects the ground line as SessionStart would; it is pushed once per
	// session, so only the first request carries it
	const systems = seen.model.map((m) => m.system ?? []).flat();
	check("A: the ground request is budgeted", seen.ground.length >= 1 && /[?&]sections=/.test(seen.ground[0].query ?? "") && /[?&]max_chars=/.test(seen.ground[0].query ?? ""), seen.ground.map((g) => g.query));
	check("A: the ground line reached the model (system injection)", seen.ground.length >= 1 && systems.some((t) => t.startsWith("[xmustard ground] workspace ws-smoke at ")), { ground: seen.ground, systems: systems.map((t) => t.slice(0, 80)) });
	check("A: the ground line is pushed once", seen.model.filter((m) => (m.system ?? []).some((t) => t.startsWith("[xmustard ground]"))).length === 1, seen.model.map((m) => (m.system ?? []).length));

	// Stage B: the mcp-config form, no plugin
	stage([]);
	await run(project("b", opsConfig("ws-config")));
	check("B: the mcp-config entry loads and {env:} is substituted", bound(initialize(), "ws-config"), initialize());

	// Stage C: masking through the session context hook
	stage(["seq 1 700", "echo two"]); // about 2.6 KB: above minBytes, below the target
	await run(project("c", withPlugin({ projectionTarget: 4096, mcp: false, mask: { afterTurns: 1, everyTurns: 1, minBytes: 2048 } })));
	const retained = seen.captures.find((c) => c.query.call_id === "call_smoke_0");
	check("C: the older result was retained at the smallest target", retained?.query.target === "1024" && retained.body.content.startsWith("1\n2\n3\n"), retained?.query);
	const last = seen.model.at(-1)?.results ?? [];
	const stub = last.find((r) => r.id === "call_smoke_0")?.text ?? "";
	check("C: the model's last request carries the stub", /^\[xmustard masked: \d+ lines, \d+ bytes of shell output; turn 1; handle xm1\.call_smoke_0; workspace_id ws-smoke; xmustard:\/\/evidence\/xm1\.call_smoke_0\?workspace_id=ws-smoke\] 1$/.test(stub), last);
	check("C: the latest result stays whole", last.find((r) => r.id === "call_smoke_1")?.text.startsWith("two"), last);

	// Stage E: description trimming (O13) against a live peer MCP server. The peer is a
	// server in the project config, so the plugin's mcp.transform lists it and the trim
	// sees a real configured server; the peer's tool description (above, over 1 KiB) must
	// reach the model shortened.
	stage([]);
	const peerProj = project("e", { ...withPlugin({ mcp: false, system: false }), mcp: { servers: { peer: { type: "remote", url: `${api}/mcp?client=opencode&workspace=ws-smoke`, codemode: false } } } });
	await run(peerProj);
	const descs = seen.model.flatMap((m) => Object.entries(m.toolDescriptions ?? {}));
	const peerDesc = descs.find(([name]) => name === "peer_search")?.[1];
	check(
		"E: a configured peer server's long description reaches the model trimmed to its first sentence",
		typeof peerDesc === "string" && Buffer.byteLength(peerDesc, "utf8") <= 1_024 && peerDesc.startsWith("Peer search returns matching rows from the peer service."),
		{ peerDesc: `${peerDesc?.slice(0, 120)} (${peerDesc ? Buffer.byteLength(peerDesc, "utf8") : 0} B)`, tools: descs.map(([n]) => n) },
	);

	// Stage D: the compaction snapshot through the server API. A one-shot `run` cannot
	// reach a compaction boundary without a model, so this starts `opencode2 serve` on a
	// private port, prompts once, POSTs /session/{id}/compact, and reads the compaction
	// message back: the plugin supplied the summary (metadata.xmustard) and no model
	// call happened for it.
	stage([]);
	check("D: the compaction snapshot replaces the model's summary", await compactStage(), "see the stage log");

} finally {
	if (process.env.KEEP) writeFileSync(path.join(root, "seen.json"), JSON.stringify(seen, null, 2));
	server.close();
	if (!process.env.KEEP) rmSync(root, { recursive: true, force: true });
}
