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
// the result says how much was removed. Which tools are another server's is decided
// against the configured MCP server names: an MCP tool's namespace (OpenCode puts the
// server name in `options.namespace`, seen live on 2.4.5 as `peer_search` with
// `options.namespace: "peer"`) or its id prefix must name a server the user configured.
// OpenCode's own plugin tools are namespaced too (`opencode`, `opencode.session`,
// `automation`, `browser`, `machine`), so a namespace alone proves nothing; and when
// the configured names are not known the transform trims nothing rather than
// everything, because another integration's tool must never be rewritten.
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
// effective name, "<namespace>_<name>" for a namespaced tool, and the namespace lives
// in `options.namespace` (checked live on 2.4.5: an MCP tool came as
// `{id: "peer_search", name: "search", options: {namespace: "peer"}}`; OpenCode's own
// plugin tools carry `opencode`, `opencode.session`, `automation` and so on). The
// top-level `namespace` is kept for a version that moves it there.
export interface ToolView {
	readonly id: string;
	readonly name?: string;
	readonly namespace?: string;
	readonly options?: { readonly namespace?: string };
	description?: string;
}

// ToolEditorView is the tool transform editor as far as trimming reads it: the tools
// it lists and the writer for one of them. The live editor (2.4.5) exposes
// list/get/namespace/add/update/remove and no `servers()`; the configured server names
// come from the mcp transform editor's `list()`, which the caller passes in.
export interface ToolEditorView {
	list(): Iterable<ToolView>;
	update(id: string, fn: (tool: ToolView) => void): unknown;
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

// namespaceOf reads a tool's namespace: `options.namespace` (where 2.x puts it), else
// the top-level `namespace` a future version may expose.
export function namespaceOf(t: ToolView): string | undefined {
	const ns = t.options?.namespace ?? t.namespace;
	return typeof ns === "string" && ns !== "" ? ns : undefined;
}

// isMcpTool reports a tool another MCP server registered. An MCP tool is one whose
// namespace (2.x's `options.namespace`) or id prefix names a server the user
// configured: OpenCode namespaces its own plugin tools too (`opencode`,
// `opencode.session`, `automation`, `browser`, `machine`), so a namespace alone proves
// nothing, and the check must fail closed. When the configured server names are not
// known nothing is trimmed: another integration's tool must never be rewritten.
// OpenCode 1.x built-ins whose names hold an underscore (reduce.ts keeps the same set):
// none is ever another server's tool, whatever a configured server is called.
const UNDERSCORED_BUILTINS = new Set(["apply_patch", "plan_enter", "plan_exit"]);

export function isMcpTool(t: ToolView, servers?: Iterable<string>): boolean {
	if (servers === undefined) return false;
	const names = [...servers].filter((n) => n !== "");
	if (names.length === 0) return false;
	if (UNDERSCORED_BUILTINS.has(t.id)) return false;
	// OpenCode names a namespaced tool "<namespace>.<name>" with the namespace sanitized
	// the same way a server name is (Xn = KS({name})), so compare sanitized names.
	const ns = namespaceOf(t);
	if (ns !== undefined) {
		for (const name of names) {
			if (ns === sanitize(name)) return true;
		}
	}
	const id = t.id;
	for (const name of names) {
		if (id.startsWith(`${sanitize(name)}_`)) return true;
	}
	return false;
}

// trimmedDescription is the description the transform writes for t, or undefined when
// t is not a peer MCP tool or already fits. `servers` names the configured MCP servers:
// without them nothing is trimmed (fail closed), so an underscored tool from another
// plugin is never rewritten. The 2.x editor's `update` writes a tool's fields;
// `list()` entries are not guaranteed to be the live registration.
export function trimmedDescription(t: ToolView, serverName: string, maxBytes: number = DESCRIPTION_MAX_BYTES, servers?: Iterable<string>): string | undefined {
	if (ownTool(t.id, serverName) || !isMcpTool(t, servers)) return undefined;
	if (typeof t.description !== "string" || t.description === "") return undefined;
	const before = Buffer.byteLength(t.description, "utf8");
	if (before <= maxBytes) return undefined;
	const after = shorten(t.description, maxBytes);
	return Buffer.byteLength(after, "utf8") < before ? after : undefined;
}
