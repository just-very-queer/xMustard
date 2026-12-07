// The compaction snapshot for PAR-HAR-04: at OpenCode 2.x's session "compaction"
// hook (@opencode/plugin 2.0.1 promise/session.d.ts SessionCompaction) the plugin
// supplies the summary itself by setting `result`, so the model is never asked to
// summarize; the summary names every large output that compaction would otherwise
// remove from context, behind a live evidence handle.
//
// The snapshot is priority tiered and bounded (2 KiB by default): goal, latest
// request, open failures with the last line and a handle, modified and read files,
// memory proposals awaiting a verifier, memory decisions, and the recoverable
// outputs. It is derived from this session's request messages and is never verified
// memory; it says so on its first line.
//
// Nothing the summary replaces is left unrecoverable: every tool result of 1 KiB or
// more (Go issues no handle below that) is retained through the capture route behind
// its own handle. The summary can name only MAX_SNAPSHOT_HANDLES of them, so when
// more exist the whole handle list is retained as one index document, behind the
// extra handle the summary's header names; the summary then says how many outputs
// that index carries. When any retention fails, or capture is paused, this returns a
// fallback and the caller leaves compaction to OpenCode, which is a worse summary
// but never a silent loss.

import { analyze, MASK_PREFIX, type MessageView, type ResultRef } from "./mask.ts";
import { type EvidenceRecord, isLive, type Reducer } from "./reduce.ts";

export const COMPACTION_VERSION = "xmustard.opencode-compaction/v1";
export const SNAPSHOT_HEADER = "[xmustard compaction snapshot]";
// Go issues no handle for a capture of 1 KiB or less (evidence.MinCaptureTarget),
// so a smaller result is listed by its size alone.
export const RETAIN_MIN_BYTES = (1 << 10) + 1;
// Most outputs one compaction retains; beyond it OpenCode's own compaction runs.
export const MAX_RETAIN_PER_COMPACTION = 256;
// The summary (and metadata) can name at most this many handles inline; beyond it the
// whole list goes into a retained index document the summary points at.
export const MAX_SNAPSHOT_HANDLES = 64;
// The retained index document's tool name: it is never a built-in or MCP name, so the
// capture route's family selection leaves it to the text family.
export const INDEX_TOOL = "xmustard_compaction_index";
export const INDEX_HEADER = "[xmustard compaction index]";
// Most handles one compactor process remembers having issued, so a long-lived server
// never grows without bound.
const MAX_INDEX_CACHE = 64;
// Most retentions in flight at once: a slow daemon must not hold the compaction hook
// for one round trip per output.
const RETAIN_CONCURRENCY = 4;

// mapLimit runs fn over items with at most `limit` in flight, keeping order; the
// first rejection stops new work from starting and is rethrown.
async function mapLimit<T, R>(items: readonly T[], limit: number, fn: (item: T) => Promise<R>): Promise<R[]> {
	const out = new Array<R>(items.length);
	let next = 0;
	let failed: unknown;
	const worker = async () => {
		while (failed === undefined && next < items.length) {
			const i = next++;
			try {
				out[i] = await fn(items[i]);
			} catch (err) {
				failed = err;
			}
		}
	};
	await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker));
	if (failed !== undefined) throw failed;
	return out;
}

// CompactionView is the 2.x "compaction" hook input: a SessionContext plus an
// optional `result` OpenCode reads after the hooks ran. `system` is unused here and
// named for structural parity with the context hook.
export interface CompactionView {
	readonly sessionID: string;
	readonly system?: ReadonlyArray<{ readonly type?: string; readonly text?: string }>;
	messages: MessageView[];
	result?: { summary: string; metadata?: Record<string, unknown> };
	// OpenCode passes its hook an abort signal on some versions; retention stops when
	// it fires and compaction is left to OpenCode rather than half-retained.
	readonly signal?: AbortSignal;
}

export interface CompactionConfigView {
	enabled: boolean;
	snapshotBytes: number;
}

interface Line {
	text: string;
}

// Lines accumulates snapshot lines up to a UTF-8 byte budget. A line that does not
// fit is dropped rather than cut: the handle on it must stay whole.
class Lines {
	private readonly max: number;
	private readonly out: string[] = [];
	private used = 0;
	reserve = 0; // bytes kept free for a line that must follow
	constructor(max: number) {
		this.max = max;
	}
	fits(line: string): boolean {
		return this.used + Buffer.byteLength(line, "utf8") + (this.out.length ? 1 : 0) + this.reserve <= this.max;
	}
	add(line: string): boolean {
		if (!this.fits(line)) return false;
		this.used += Buffer.byteLength(line, "utf8") + (this.out.length ? 1 : 0);
		this.out.push(line);
		return true;
	}
	section(heading: string, items: readonly string[]): number {
		if (items.length === 0 || !this.fits(heading)) return 0;
		const mark = this.out.length;
		const used = this.used;
		this.add(heading);
		let n = 0;
		for (const item of items) {
			if (!this.add(item)) break;
			n++;
		}
		if (n === 0) {
			this.out.length = mark;
			this.used = used;
		}
		return n;
	}
	text(): string {
		return this.out.join("\n");
	}
}

const isObject = (v: unknown): v is Record<string, unknown> => !!v && typeof v === "object" && !Array.isArray(v);
const oneLine = (s: string): string => s.replace(/\s+/g, " ").trim();
const clip = (s: string, n: number): string => {
	const one = oneLine(s);
	return one.length > n ? `${one.slice(0, n - 1)}…` : one;
};
const bytesOf = (s: string): number => Buffer.byteLength(s, "utf8");

// userText is one user message's text: its text parts joined.
export function userText(m: MessageView): string {
	return m.content
		.filter((p) => p.type === "text")
		.map((p) => (p as { text?: unknown }).text)
		.filter((t): t is string => typeof t === "string" && t.trim() !== "")
		.join("\n");
}

// labelOf names a result briefly: the command, path or query it ran on.
export function labelOf(r: ResultRef): string {
	const input = isObject(r.input) ? r.input : {};
	for (const k of ["command", "cmd"]) {
		if (typeof input[k] === "string" && input[k] !== "") return `${r.tool} \`${clip(String(input[k]), 60)}\``;
	}
	for (const k of ["file_path", "path", "filePath", "pattern", "query", "q"]) {
		if (typeof input[k] === "string" && input[k] !== "") return `${r.tool} ${clip(String(input[k]), 60)}`;
	}
	return r.tool;
}

// failureKey groups results that re-run the same thing: a later success closes an
// earlier failure with the same key.
export function failureKey(r: ResultRef): string {
	return `${r.tool}\u0000${JSON.stringify(r.input ?? {})}`;
}

// lastLine is a failure's last line of tool output: never the adapter's stub.
export function lastLine(text: string, max = 140): string {
	const lines = text.split("\n").filter((l) => l.trim() !== "" && !l.startsWith(MASK_PREFIX));
	return clip(lines.at(-1) ?? "", max);
}

// memoryOf reads an xMustard remember/verify result (JSON, maybe with a footer).
function memoryOf(r: ResultRef): Record<string, unknown> | undefined {
	if (r.isError) return undefined;
	try {
		const v = JSON.parse(r.text.split(/\n\[xmustard (?:evidence|injection-check)\] /)[0]) as unknown;
		return isObject(v) ? v : undefined;
	} catch {
		return undefined;
	}
}

export interface SnapshotFailure {
	id: string; // the call id, so a handle attaches to the right failure
	tool: string;
	turn: number;
	line: string;
}

export interface Snapshot {
	goal?: string;
	latest_request?: string;
	failures: SnapshotFailure[];
	modified_files: string[];
	read_files: string[];
	proposals: string[];
	decisions: string[];
}

const EDIT_TOOLS = new Set(["write", "edit", "patch", "apply_patch", "multiedit"]);
const WRITE_PATH_KEYS = ["file_path", "path", "filePath", "target_file", "file"];

function inputPath(r: ResultRef): string | undefined {
	if (!isObject(r.input)) return undefined;
	for (const k of WRITE_PATH_KEYS) if (typeof r.input[k] === "string" && r.input[k] !== "") return r.input[k];
	return undefined;
}

// snapshotOf derives the structured snapshot from the request's messages.
export function snapshotOf(messages: ReadonlyArray<MessageView>): Snapshot {
	const snap: Snapshot = { failures: [], modified_files: [], read_files: [], proposals: [], decisions: [] };
	const users = messages.filter((m) => m.role === "user").map(userText).filter((t) => t.trim() !== "");
	if (users.length > 0) {
		snap.goal = clip(users[0], 240);
		const latest = users.at(-1);
		if (latest !== undefined && latest !== users[0]) snap.latest_request = clip(latest, 200);
	}
	const { results } = analyze(messages);
	// open failures: the latest failure of each key with no later success of that key
	const settled = new Set<string>();
	for (let i = results.length - 1; i >= 0; i--) {
		const r = results[i];
		const key = failureKey(r);
		if (settled.has(key)) continue;
		settled.add(key);
		if (!r.isError) continue;
		snap.failures.push({ id: r.id, tool: labelOf(r), turn: r.turn, line: lastLine(r.text) });
	}
	const modified = new Set<string>();
	const read = new Set<string>();
	for (const r of results) {
		const p = inputPath(r);
		if (!p) continue;
		if (EDIT_TOOLS.has(r.tool)) modified.add(p);
		else if (r.tool === "read") read.add(p);
	}
	snap.modified_files = [...modified].slice(0, 8);
	snap.read_files = [...read].filter((p) => !modified.has(p)).slice(0, 8);
	for (const r of results) {
		if (!/_(?:remember|verify)$/.test(r.tool)) continue;
		const m = memoryOf(r);
		if (!m || typeof m.id !== "string") continue;
		const status = typeof m.status === "string" ? m.status : "unknown";
		const title = typeof m.title === "string" && m.title ? ` "${clip(m.title, 60)}"` : "";
		if (/_remember$/.test(r.tool) && (status === "pending" || status === "proposed")) snap.proposals.push(`- ${m.id}${title} (${status})`);
		else if (/_remember$/.test(r.tool)) snap.decisions.push(`- remembered ${m.id}${title} (${status})`);
		else snap.decisions.push(`- verify ${String((isObject(r.input) ? r.input.entry_id : undefined) ?? m.id)} → ${status}`);
	}
	snap.proposals = snap.proposals.slice(-3);
	snap.decisions = snap.decisions.slice(-3);
	return snap;
}

export interface HandleLine {
	label: string;
	bytes: number;
	handle: string;
}

// handleRef names one handle in the summary: expand it through the MCP evidence
// resource (the model reaches resources/read on the xMustard server; Pi's
// xmustard_expand is Pi's name for the same retrieval).
function handleRef(handle: string, workspaceId: string | undefined): string {
	return workspaceId ? `xmustard://evidence/${handle}?workspace_id=${workspaceId}` : `xmustard://evidence/${handle}`;
}

// indexBody is the retained document listing every recoverable output, newest first.
export function indexBody(lines: readonly HandleLine[], workspaceId: string | undefined): string {
	const out = [
		`${INDEX_HEADER} ${COMPACTION_VERSION}. Derived from this OpenCode session by the xMustard plugin; not verified memory.`,
		`It lists every tool output this compaction removed from model context, newest first (${lines.length} in all), each behind a live handle.`,
		workspaceId ? `Read one with resources/read uri=<handle> (workspace_id ${workspaceId}).` : "Read one with resources/read uri=<handle>.",
		"Recoverable outputs (newest first):",
		...[...lines].reverse().map((h) => `- ${h.label}, ${h.bytes} B → ${handleRef(h.handle, workspaceId)}`),
	];
	return out.join("\n");
}

// renderSnapshot renders the snapshot within maxBytes, highest tier first. indexRef,
// when set, names the retained index document that lists every handle this compaction
// issued, and overflow says how many handles the summary itself does not name; both
// are stated in the header and on a trailing line so nothing is silently dropped.
export function renderSnapshot(
	snap: Snapshot,
	handles: readonly HandleLine[],
	workspaceId: string | undefined,
	maxBytes: number,
	failureHandles: ReadonlyMap<string, string> = new Map(),
	indexRef?: string,
	overflow = 0,
): string {
	const L = new Lines(maxBytes);
	const total = handles.length + overflow;
	const extra = indexRef ? ` (all ${total} through ${handleRef(indexRef, workspaceId)})` : "";
	L.add(`${SNAPSHOT_HEADER} Derived from this OpenCode session by the xMustard plugin; not verified memory.${
		handles.length ? ` ${handles.length} earlier tool output(s) are named below${extra}.` : ""
	}`);
	if (snap.goal) L.add(`Goal: ${snap.goal}`);
	if (snap.latest_request) L.add(`Latest request: ${snap.latest_request}`);
	const failureLine = (f: SnapshotFailure, handle?: string): string =>
		`- ${f.tool} (turn ${f.turn}): ${f.line || "failed"}${handle ? ` → ${handle}` : ""}`;
	L.section(snap.failures.length > 3 ? `Open failures (${snap.failures.length}, newest first):` : "Open failures:", snap.failures.slice(0, 3).map((f) => failureLine(f, failureHandles.get(f.id))));
	if (snap.modified_files.length) L.add(`Modified files: ${clip(snap.modified_files.join(", "), 300)}`);
	if (snap.read_files.length) L.add(`Read files: ${clip(snap.read_files.join(", "), 240)}`);
	L.section("Memory proposals awaiting a distinct verifier:", snap.proposals);
	L.section("Memory decisions this session:", snap.decisions);
	const shown = [...handles].reverse();
	// The line that must follow the list: the index, which is the only path to the
	// outputs the budget cut, or, with nothing cut for lack of room, the count.
	const tail = overflow && indexRef ? `(+${overflow} older output(s) not named here; ${handleRef(indexRef, workspaceId)} lists all ${total})` : "";
	L.reserve = bytesOf(tail) + 1;
	const n = L.section("Recoverable outputs (newest first):", shown.map((h) => `- ${h.label}, ${h.bytes} B → ${h.handle}`));
	L.reserve = 0;
	if (tail) L.add(tail);
	else if (n < shown.length) L.add(`(+${shown.length - n} more; retain fewer outputs or widen XMUSTARD_OPENCODE_SNAPSHOT_BYTES)`);
	return L.text();
}

export interface CompactionOutcome {
	summary: string;
	metadata: Record<string, unknown>;
}

// CompactionOptions bounds one build: a signal stops retention early (the hook leaves
// compaction to OpenCode), and an optional cache reuses an index document already
// retained for the same handle list, so a re-run of the hook captures nothing twice.
export interface CompactionOptions {
	signal?: AbortSignal;
	indexCache?: Map<string, { handle: string; expiresAt?: string }>;
}

// buildCompaction assembles the snapshot, or returns a reason to leave compaction to
// OpenCode. It never throws.
export async function buildCompaction(
	view: CompactionView,
	reducer: Reducer,
	cfg: CompactionConfigView,
	workspaceId: string | undefined,
	opts: CompactionOptions = {},
): Promise<CompactionOutcome | { fallback: string }> {
	const signal = opts.signal;
	if (signal?.aborted) return { fallback: "compaction aborted" };
	const snap = snapshotOf(view.messages);
	const { results } = analyze(view.messages);
	const summarized = results.filter((r) => bytesOf(r.text) >= RETAIN_MIN_BYTES);
	const hasContent =
		!!snap.goal || !!snap.latest_request || snap.failures.length > 0 || snap.modified_files.length > 0 || snap.read_files.length > 0 || summarized.length > 0;
	if (!hasContent) return { fallback: "nothing to snapshot" };
	if (summarized.length > MAX_RETAIN_PER_COMPACTION) {
		return { fallback: `${summarized.length} outputs would need retaining (limit ${MAX_RETAIN_PER_COMPACTION})` };
	}
	const now = Date.now();
	const handles = new Map<string, string>();
	for (const r of summarized) {
		const rec = reducer.handle(r.id);
		if (rec && isLive(rec.expires_at, now)) handles.set(r.id, rec.handle);
	}
	const needs = summarized.filter((r) => !handles.has(r.id));
	if (needs.length > 0 && reducer.capturer.paused) {
		return { fallback: `capture paused: ${reducer.capturer.paused}` };
	}
	try {
		const retained = await mapLimit(needs, RETAIN_CONCURRENCY, async (r) => {
			if (signal?.aborted) throw new Error("compaction aborted");
			const outcome = { tool: r.tool, sessionID: view.sessionID, callID: r.id, input: r.input ?? {}, ...(r.isError ? { error: r.text } : { text: r.text }) };
			const rec: EvidenceRecord | undefined = await reducer.retain(outcome);
			if (!rec) throw new Error(`no handle for ${labelOf(r)}`);
			return rec.handle;
		});
		needs.forEach((r, i) => handles.set(r.id, retained[i]));
	} catch (err) {
		return { fallback: err instanceof Error ? err.message : String(err) };
	}
	if (signal?.aborted) return { fallback: "compaction aborted" };
	// name a handle on a failure line too, so the model can recover what failed
	const failureHandles = new Map<string, string>();
	for (const f of snap.failures) {
		const h = handles.get(f.id);
		if (h) failureHandles.set(f.id, h);
	}
	const all: HandleLine[] = summarized.map((r) => ({ label: labelOf(r), bytes: bytesOf(r.text), handle: handles.get(r.id) as string }));
	// The summary names the newest MAX_SNAPSHOT_HANDLES. Anything older still has a
	// live handle, so more than that many means one index document is retained to name
	// every one: nothing the summary replaces is left unrecoverable.
	let lines = all.slice(-MAX_SNAPSHOT_HANDLES);
	let overflow = all.length - lines.length;
	let indexHandle: string | undefined;
	if (overflow > 0) {
		const body = indexBody(all, workspaceId);
		const key = `${workspaceId ?? ""}\u0000${all.map((h) => h.handle).join(",")}`;
		// a cached index handle is reused only while it is still live: every other handle
		// is re-checked against EXPIRY_MARGIN_MS, so a cached one must be too, or the
		// summary names an index document that is expiring or gone.
		const cachedIndex = opts.indexCache?.get(key);
		const at = Date.now();
		if (cachedIndex !== undefined && isLive(cachedIndex.expiresAt, at)) indexHandle = cachedIndex.handle;
		if (indexHandle === undefined) {
			try {
				const rec = await reducer.retain({ tool: INDEX_TOOL, sessionID: view.sessionID, callID: `compaction-index:${all[0].handle}`, input: {}, text: body });
				if (!rec) return { fallback: "no handle for the compaction index" };
				indexHandle = rec.handle;
				if (opts.indexCache) {
					opts.indexCache.set(key, { handle: indexHandle, expiresAt: rec.expires_at });
					for (const oldest of opts.indexCache.keys()) {
						if (opts.indexCache.size <= MAX_INDEX_CACHE) break;
						opts.indexCache.delete(oldest);
					}
				}
			} catch (err) {
				return { fallback: `retaining the compaction index: ${err instanceof Error ? err.message : String(err)}` };
			}
		}
	}
	const summary = renderSnapshot(snap, lines, workspaceId, cfg.snapshotBytes, failureHandles, indexHandle, overflow);
	return {
		summary,
		metadata: {
			xmustard: {
				version: COMPACTION_VERSION,
				derived: true,
				verified_memory: false,
				...(workspaceId ? { workspace_id: workspaceId } : {}),
				// every handle this compaction issued: the named ones, then the index
				handles: [...lines.map((h) => h.handle), ...(indexHandle ? [indexHandle] : [])],
				...(overflow > 0 ? { overflow, index_handle: indexHandle } : {}),
				summary_bytes: bytesOf(summary),
			},
		},
	};
}

// createCompactor returns the 2.x "compaction" hook: it sets `view.result` when it
// can carry the handles, and leaves it unset (OpenCode's own summary) otherwise.
export function createCompactor(cfg: CompactionConfigView, reducer: Reducer, workspace: () => Promise<string | undefined>) {
	const indexCache = new Map<string, { handle: string; expiresAt?: string }>();
	return async (view: CompactionView): Promise<void> => {
		if (!cfg.enabled) return;
		try {
			const ws = await workspace().catch(() => undefined);
			const out = await buildCompaction(view, reducer, cfg, ws, { signal: view.signal, indexCache });
			if ("fallback" in out) return;
			view.result = { summary: out.summary, metadata: out.metadata };
		} catch {
			// fail open: OpenCode's own compaction runs
		}
	};
}
