// O13: trimming another MCP server's tool descriptions through the 2.x tool
// `transform` editor (@opencode/plugin 2.0.1 promise/tool.d.ts ToolEditor). OpenCode
// sends every registered tool's description to the provider on every request; a
// verbose peer server can spend thousands of tokens on prose an agent does not need.
//
// xMustard's own nine tools are never touched: the server budgets their descriptions
// (api-go/internal/mcpserver/descriptions_test.go pins the 1,697-byte total), and
// rewriting them here would drift from the documented surface. Only tools registered
// by another MCP server are shortened, and only when they exceed the cap; the first
// sentence is kept (through its terminator) so the tool still says what it does, and
// the result says how much was removed. The editor's `namespace` decides that when it
// is set; otherwise only an id under a configured server's name qualifies, so another
// plugin's `<namespace>_<tool>` (or a built-in OpenCode later adds with an underscore)
// is left alone.
//
// The trim is applied once per registration pass: an editor is opened on every MCP
// reload, and the transform re-reads each tool, so applying it to an already-trimmed
// description changes nothing. A description with no sentence boundary inside the cap
// is cut at a word boundary and ends with an ellipsis.

import { sanitize } from "./reduce.ts";

// Most bytes a peer tool description is kept at. It is well above the longest of
// xMustard's own nine (the server's own budget is 1,697 bytes in total), so only a
// genuinely verbose peer is affected.
export const DESCRIPTION_MAX_BYTES = 1_024;

// ToolView is one registered tool as the transform editor exposes it: `id` is the
// effective name, "<namespace>_<name>" for an MCP tool.
export interface ToolView {
	readonly id: string;
	readonly name?: string;
	readonly namespace?: string;
	description?: string;
}

// ToolEditorView is the tool transform editor as far as trimming reads it: the tools it
// lists, the writer for one of them, and the configured MCP server names when the
// version exposes them.
export interface ToolEditorView {
	list(): Iterable<ToolView>;
	update(id: string, fn: (tool: ToolView) => void): unknown;
	servers?(): Iterable<string>;
}

const SENTENCE_END = new Set([".", "!", "?", "\n"]);
const ONE_LINE = /\s+/g;

// shorten keeps the first sentence (through its terminator) when that fits the cap,
// else cuts at a word boundary and appends an ellipsis. Returns the description
// unchanged when it already fits.
export function shorten(description: string, maxBytes: number = DESCRIPTION_MAX_BYTES): string {
	if (Buffer.byteLength(description, "utf8") <= maxBytes) return description;
	const text = description.replace(ONE_LINE, " ").trim();
	// the first sentence's terminator, preferring a boundary that leaves a real sentence
	for (let i = 0; i < text.length; i++) {
		if (!SENTENCE_END.has(text[i])) continue;
		const candidate = text.slice(0, i + 1).trim();
		if (candidate.length > 0 && Buffer.byteLength(candidate, "utf8") <= maxBytes) return candidate;
		break;
	}
	// no sentence fits: cut at the last word boundary inside the cap, minus the ellipsis
	const ellipsis = "…";
	const room = maxBytes - Buffer.byteLength(ellipsis, "utf8");
	let cut = "";
	let bytes = 0;
	for (const word of text.split(" ")) {
		const next = cut === "" ? word : `${cut} ${word}`;
		const size = Buffer.byteLength(next, "utf8");
		if (size > room) break;
		cut = next;
		bytes = size;
	}
	if (bytes === 0) {
		// a single word longer than the cap: hard cut on a rune boundary
		let out = "";
		for (const ch of text) {
			if (Buffer.byteLength(out + ch, "utf8") > room) break;
			out += ch;
		}
		cut = out;
	}
	return `${cut}${ellipsis}`;
}

// ownTool reports one of xMustard's own nine tools: its name starts with this
// server's prefix (the MCP entry's name). Their descriptions are the server's.
export function ownTool(id: string, serverName: string): boolean {
	return id.startsWith(`${sanitize(serverName)}_`);
}

// isMcpTool reports a tool another MCP server registered. Preferred signal: the
// editor's `namespace`, which OpenCode sets to the server's name for an MCP tool and
// leaves unset for a built-in or a plugin's own tool. Only when the editor gives no
// namespace does the name stand in: a built-in has no underscore (2.0.1) or a fixed
// one, and an underscored name that is neither a known built-in nor a known MCP
// server's `<server>_<tool>` is left alone (the Go shaper treats an underscored name
// as a plugin's `<namespace>_<tool>` too, so trimming it would reach into another
// integration's surface).
const UNDERSCORED_BUILTINS = new Set(["apply_patch", "plan_enter", "plan_exit"]);

export function isMcpTool(t: ToolView, servers?: Iterable<string>): boolean {
	if (typeof t.namespace === "string" && t.namespace !== "") return true;
	const id = t.id;
	if (!id.includes("_") || UNDERSCORED_BUILTINS.has(id)) return false;
	if (servers === undefined) return true;
	// the id's prefix names a configured MCP server (its own name, or a namespace the
	// tool registered under); anything else is some other plugin's tool, left alone
	for (const name of servers) {
		if (name !== "" && id.startsWith(`${name}_`)) return true;
	}
	return false;
}

// trimmedDescription is the description the transform writes for t, or undefined when
// t is not a peer MCP tool or already fits. `servers` names the configured MCP servers
// when known: an underscored id under none of them is another plugin's tool, which
// this transform does not touch. The 2.x editor's `update` writes a tool's fields;
// `list()` entries are not guaranteed to be the live registration.
export function trimmedDescription(t: ToolView, serverName: string, maxBytes: number = DESCRIPTION_MAX_BYTES, servers?: Iterable<string>): string | undefined {
	if (ownTool(t.id, serverName) || !isMcpTool(t, servers)) return undefined;
	if (typeof t.description !== "string" || t.description === "") return undefined;
	const before = Buffer.byteLength(t.description, "utf8");
	if (before <= maxBytes) return undefined;
	const after = shorten(t.description, maxBytes);
	return Buffer.byteLength(after, "utf8") < before ? after : undefined;
}
