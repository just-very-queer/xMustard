// OpenCode 1.x entrypoint (the plugin module's `server`), checked against the 1.18.33
// source (packages/plugin/src/index.ts Hooks; opencode/src/session/tools.ts;
// tool/tool.ts). It registers the MCP server through the `config` hook, reduces
// results through "tool.execute.after", which 1.x passes (input, output) and reads
// back after the hook, and masks older results through
// "experimental.chat.messages.transform", which 1.x calls on every model request
// with ({info, parts}[]) and reads back:
//
// - a built-in's output is {title, output, metadata}; the model reads output (already
//   truncated to 2,000 lines / 50 KiB before the hook), and metadata.output (bash) is
//   a copy of it;
// - an MCP tool's output is the MCP CallToolResult; the model reads its text blocks,
//   joined by blank lines, truncated after the hook.
//
// Failed calls never reach the 1.x "tool.execute.after" hook; their message is a tool
// part's state.error, which the messages transform sees and masks like a result.

import { Capturer, scalarMetadata, textOf, type ToolOutcome } from "./capture.ts";
import { loadConfig, SETUP_LOOKUP_MS } from "./config.ts";
import { mcpEntry } from "./mcp.ts";
import { type EvidenceRecord, isLive, Reducer } from "./reduce.ts";
import { WorkspaceResolver } from "./workspace.ts";

export interface V1PluginInput {
	directory: string;
}

export interface V1AfterInput {
	tool: string;
	sessionID: string;
	callID: string;
	args: unknown;
}

// V1Output is a built-in's {title, output, metadata} or an MCP CallToolResult.
export interface V1Output {
	title?: string;
	output?: unknown;
	metadata?: unknown;
	content?: unknown;
}

export interface V1Hooks {
	config(config: { mcp?: Record<string, unknown> }): Promise<void>;
	"tool.execute.after"(input: V1AfterInput, output: V1Output): Promise<void>;
	"experimental.chat.messages.transform"(input: { sessionID?: string } | {}, output: { messages: { info: { role: string; sessionID?: string }; parts: V1Part[] }[] }): Promise<void>;
}

// V1Part is a 1.x message part as the messages transform sees it: a tool part
// carries its state, and a completed or failed tool's model text is state.output or
// state.error.
export interface V1Part {
	readonly type: string;
	readonly id?: string;
	readonly callID?: string;
	readonly tool?: string;
	readonly state?: { readonly status?: string; readonly input?: unknown; readonly output?: unknown; readonly error?: unknown };
}

// MCP_JOIN is how 1.x joins an MCP result's text blocks for the model.
const MCP_JOIN = "\n\n";

export function outcomeV1(i: V1AfterInput, out: V1Output): ToolOutcome | undefined {
	const call = { tool: i.tool, sessionID: i.sessionID, callID: i.callID, input: i.args };
	if (typeof out.output === "string") return { ...call, text: out.output, metadata: scalarMetadata(out.metadata) };
	const text = textOf(out.content, MCP_JOIN);
	return text === undefined ? undefined : { ...call, text };
}

// outcomeV1Failed is a failed call's ToolOutcome from a tool part's state.error: 1.x
// never passes a failure to "tool.execute.after", so the messages transform is the
// only place a failed result can be retained and masked.
export function outcomeV1Failed(p: V1Part, sessionID: string): ToolOutcome | undefined {
	const state = p.state;
	if (!state || state.status !== "error" || typeof p.callID !== "string" || typeof state.error !== "string") return undefined;
	return { tool: p.tool ?? "", sessionID, callID: p.callID, input: state.input ?? {}, error: state.error };
}

export function applyV1(out: V1Output, text: string): void {
	if (typeof out.output === "string") out.output = text;
	else out.content = [{ type: "text", text }];
}

// maskV1 is the 1.x masking seam. It applies 2.x's window policy (mask.ts Masker)
// over a request's parts: tool results older than `afterTurns` assistant turns are
// replaced by a stub naming a retained handle, in that request only. The latest
// failure is never masked, a result already carrying a stub is not masked again, and
// any failure leaves the parts exactly as 1.x built them.
export const V1_MASK_PREFIX = "[xmustard masked: ";

// turnIndex stamps each tool result with the assistant turns up to it (1-based).
interface V1Result {
	message: number; // index into messages
	parts: V1Part[];
	part: number;
	id: string;
	tool: string;
	turn: number;
	text: string;
	isError: boolean;
	input: unknown;
}

export function analyzeV1(messages: ReadonlyArray<{ info: { role: string }; parts: ReadonlyArray<V1Part> }>): { turn: number; results: V1Result[] } {
	let turn = 0;
	const calls = new Map<string, unknown>();
	const results: V1Result[] = [];
	messages.forEach((m, mi) => {
		if (m.info.role === "assistant") turn++;
		m.parts.forEach((p, pi) => {
			if (p.type === "tool" && typeof p.callID === "string") calls.set(p.callID, p.state?.input);
			if (p.type !== "tool" || typeof p.callID !== "string" || !p.state) return;
			const s = p.state;
			const text = s.status === "completed" ? (typeof s.output === "string" ? s.output : textOf(s.output) ?? "") : s.status === "error" && typeof s.error === "string" ? s.error : undefined;
			if (text === undefined) return;
			results.push({ message: mi, parts: m.parts as V1Part[], part: pi, id: p.callID, tool: p.tool ?? "", turn, text, isError: s.status === "error", input: calls.get(p.callID) });
		});
	});
	return { turn, results };
}

// Most call ids a long-lived 1.x process remembers stubs for, so the map never grows
// without bound (mask.ts bounds its sessions the same way).
const MAX_V1_STUBS = 1_024;

export class V1Masker {
	private readonly afterTurns: number;
	private readonly minBytes: number;
	private readonly reducer: Reducer;
	private readonly now: () => number;
	// the stub and the handle's expiry, so an expired stub is dropped from the request
	// rather than naming a handle the model can no longer recover (mask.ts does the same)
	private readonly stubs = new Map<string, { text: string; expiresAt?: string }>();

	constructor(cfg: { afterTurns: number; minBytes: number }, reducer: Reducer, now: () => number = Date.now) {
		this.afterTurns = cfg.afterTurns;
		this.minBytes = cfg.minBytes;
		this.reducer = reducer;
		this.now = now;
	}

	async apply(output: { messages: { info: { role: string }; parts: V1Part[] }[] }, sessionID: string): Promise<void> {
		try {
			const { turn, results } = analyzeV1(output.messages);
			const latestFailure = results.findLast((r) => r.isError);
			for (const r of results) {
				if (r.isError && r === latestFailure) continue;
				if (turn - r.turn < this.afterTurns) continue;
				if (!this.reducer.maskable(r.tool)) continue;
				if (r.text.startsWith(V1_MASK_PREFIX)) continue;
				let stub = this.stubs.get(r.id);
				if (stub !== undefined && !isLive(stub.expiresAt, this.now())) {
					// an expired stub names a handle the model can no longer expand: drop it and
					// retain a fresh one below, as mask.ts does
					this.stubs.delete(r.id);
					stub = undefined;
				}
				if (stub === undefined) {
					if (Buffer.byteLength(r.text, "utf8") < this.minBytes) continue;
					const outcome = { tool: r.tool, sessionID, callID: r.id, input: r.input ?? {}, ...(r.isError ? { error: r.text } : { text: r.text }) };
					const rec: EvidenceRecord | undefined = this.reducer.handle(r.id) ?? (await this.reducer.retain(outcome));
					if (!rec) continue;
					stub = { text: this.stubFor(r, rec), expiresAt: rec.expires_at };
					this.stubs.delete(r.id);
					this.stubs.set(r.id, stub);
					for (const oldest of this.stubs.keys()) {
						if (this.stubs.size <= MAX_V1_STUBS) break;
						this.stubs.delete(oldest);
					}
				}
				const parts = output.messages[r.message].parts;
				const p = parts[r.part];
				parts[r.part] = { ...p, state: { ...p.state, status: r.isError ? "error" : "completed", ...(r.isError ? { error: stub.text } : { output: stub.text }) } };
			}
		} catch {
			// fail open
		}
	}

	private stubFor(r: V1Result, rec: EvidenceRecord): string {
		const first = (r.text.split("\n", 1)[0] ?? "").slice(0, 160);
		const where = rec.resource_uri ? `; ${rec.resource_uri}` : "";
		return `${V1_MASK_PREFIX}${r.text.split("\n").length} lines, ${Buffer.byteLength(r.text, "utf8")} bytes of ${r.tool} output${r.isError ? " (error)" : ""}; turn ${r.turn}; handle ${rec.handle}; workspace_id ${rec.workspace_id}${where}] ${first}`;
	}
}

export async function serverV1(input: V1PluginInput, options?: Record<string, unknown>): Promise<V1Hooks> {
	const cfg = loadConfig(options ?? {});
	const workspaces = new WorkspaceResolver(cfg);
	const reducer = new Reducer(cfg, new Capturer(cfg), () => workspaces.resolve(input.directory), "opencode/1");
	const ws = cfg.registerMcp ? await workspaces.resolve(input.directory, SETUP_LOOKUP_MS).catch(() => undefined) : undefined;
	const masker = cfg.mask.enabled ? new V1Masker(cfg.mask, reducer) : undefined;
	return {
		async config(config) {
			if (!cfg.registerMcp) return;
			config.mcp ??= {};
			config.mcp[cfg.serverName] ??= mcpEntry(cfg, ws);
		},
		async "tool.execute.after"(i, out) {
			try {
				const outcome = outcomeV1(i, out);
				const rep = outcome && (await reducer.reduce(outcome));
				if (rep) applyV1(out, rep.text);
			} catch {
				// fail open: a throwing hook fails the tool call
			}
		},
		async "experimental.chat.messages.transform"(_input, output) {
			if (!masker) return;
			const sessionID = v1SessionID(output.messages);
			await masker.apply(output, sessionID);
		},
	};
}

// v1SessionID reads the session id from a request's messages; the transform's input
// carries none, but a request's messages share it.
export function v1SessionID(messages: ReadonlyArray<{ info: { sessionID?: unknown } }>): string {
	for (const m of messages) if (typeof m.info.sessionID === "string" && m.info.sessionID !== "") return m.info.sessionID;
	return "";
}
