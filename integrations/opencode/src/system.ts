// SessionStart's substitute for OpenCode: the 2.x session "context" hook hands the
// plugin every model request's system parts before they are sent
// (@opencode/plugin 2.0.1 promise/session.d.ts SessionContext), so the plugin can
// add the ground line and the standing-memory projection to it, as Claude Code's
// SessionStart hook does.
//
// The parts are built the way api-go/cmd/xmustard-api/hooks_routes.go groundLine
// builds the hook line, from the ground route (`GET /session-grounding`). Only the
// summary line is injected — the per-entry projection is the server's, and the
// session `context` hook runs on every model request, so it must stay cheap and
// must not push a projection the hook already did. A part is added only once per
// session: the ground line is stable until memory or a run changes, and a changing
// prefix would break the provider's prompt cache.
//
// A system part OpenCode already carries a ground line in is left alone, and any
// failure leaves the system parts exactly as OpenCode built them.

import { getJSON, XmustardHttpError } from "./http.ts";
import type { PluginConfig } from "./config.ts";
import { CAPTURE_PAUSE_MS } from "./capture.ts";
import type { ContextView } from "./mask.ts";

export const GROUND_PREFIX = "[xmustard ground] ";
// The ground request is bounded: a system hook on the hot path must not stall a
// model request for a slow daemon.
export const SYSTEM_LOOKUP_MS = 1_500;
const GROUND_MAX_BYTES = 64 << 10;
// The response is requested budgeted (`sections` and `max_chars`), so a large session
// history can never push it past GROUND_MAX_BYTES into `too_large`, which would
// silently drop the ground line for the sessions that need it most. The budget keeps
// every failure, stale or trust signal as a count or flag even when its section is
// reduced, so `recent_failed_runs`, `stale_memory`, `pending_for_you` and
// `blocked_by_failing_verification` — all this line renders — survive.
export const GROUND_QUERY = "sections=summary,runs,memory&max_chars=6000";
// Most session ids a process remembers having injected, so a long-lived server never
// grows without bound.
const MAX_INJECTED_SESSIONS = 256;

// SystemPart is one system part of a request; only its text is read.
export interface SystemPart {
	readonly type?: string;
	readonly text?: string;
}

// SystemContextView is the 2.x "context" hook input, which this and mask.ts share.
export interface SystemContextView extends ContextView {
	system: SystemPart[];
}

export interface GroundingView {
	workspace_id?: string;
	summary?: string;
	recent_failed_runs?: readonly string[];
	stale_memory?: number | null;
	pending_for_you?: number | null;
	blocked_by_failing_verification?: boolean | null;
	// the budget's report, present on a budgeted request. At the counts stage a list is
	// removed from its section and its length is reported in
	// `sections.<name>.total.<member>` (groundbudget apply.go, sectionReport.Total); the
	// signals map carries a list's length only when its whole section is omitted.
	output_budget?: {
		signals?: Readonly<Record<string, unknown>>;
		sections?: Readonly<Record<string, { total?: Readonly<Record<string, unknown>>; kept?: Readonly<Record<string, unknown>> }>>;
	};
}

const count = (n: number | null | undefined): string => (typeof n === "number" ? String(n) : "?");

const numberOf = (v: unknown): number | undefined => (typeof v === "number" && Number.isFinite(v) ? v : undefined);

// sectionTotal reads the total a reduced section reported for a list at the counts
// stage: `sections.<section>.total.<member>`.
const sectionTotal = (g: GroundingView, section: string, member: string): number | undefined => numberOf(g.output_budget?.sections?.[section]?.total?.[member]);

// signalCount reads a numeric signal the budget reported for a section it omitted.
const signalCount = (g: GroundingView, member: string): number | undefined => numberOf(g.output_budget?.signals?.[member]);

// groundCount reads a count for a member: its scalar in the result, else the total of a
// section reduced to counts, else the signal of a section omitted, else undefined.
const groundCount = (g: GroundingView, section: string, member: string, scalar: number | null | undefined): number | undefined =>
	numberOf(scalar) ?? sectionTotal(g, section, member) ?? signalCount(g, member);

// groundLine renders ground's summary as the hook does (hooks_routes.go groundLine):
// workspace, root, failed runs with up to five ids, stale memory and pending memory.
export function groundLine(g: GroundingView, workspaceID: string, root: string): string {
	let runs = "?";
	if (Array.isArray(g.recent_failed_runs)) {
		const ids = g.recent_failed_runs;
		runs = String(ids.length);
		if (ids.length > 0) runs += ` (${ids.slice(0, 5).join(", ")})`;
	} else if (typeof g.blocked_by_failing_verification === "boolean") {
		// the budget reduced or omitted the runs section: use its count rather than "0",
		// and its total at the counts stage, when the list itself is gone
		runs = String(groundCount(g, "runs", "recent_failed_runs", undefined) ?? (g.blocked_by_failing_verification ? "?" : 0));
	}
	return `${GROUND_PREFIX}workspace ${workspaceID} at ${root}: ${runs} failed run(s), ${count(g.stale_memory ?? groundCount(g, "memory", "stale_memory", undefined))} stale memory, ${count(g.pending_for_you ?? groundCount(g, "memory", "pending_for_you", undefined))} pending memory await your verification. ` +
		"Changes, drift and index coverage are not sampled by hooks; the xmustard ground tool reports them.";
}

// injected reports whether the system parts already carry an xMustard ground line.
export function injected(system: ReadonlyArray<SystemPart>): boolean {
	return system.some((p) => typeof p.text === "string" && p.text.startsWith(GROUND_PREFIX));
}

interface Rooted {
	workspace_id: string;
	root_path: string;
}

export class GroundInjector {
	private readonly cfg: PluginConfig;
	private readonly workspace: () => Promise<string | undefined>;
	private readonly now: () => number;
	private readonly seen = new Map<string, number>();
	private readonly roots = new Map<string, string>();
	// After an outage the ground lookup is paused, so a session that has not yet been
	// injected retries at most once per window instead of paying the timeout on every
	// model request of the outage.
	private pausedUntil = 0;

	constructor(cfg: PluginConfig, workspace: () => Promise<string | undefined>, now: () => number = Date.now) {
		this.cfg = cfg;
		this.workspace = workspace;
		this.now = now;
	}

	// apply injects the ground line once per session. It never throws: on any failure
	// the system parts stay as OpenCode built them.
	async apply(ctx: SystemContextView): Promise<void> {
		try {
			if (!ctx?.sessionID || !Array.isArray(ctx.system) || injected(ctx.system)) return;
			if (this.seen.has(ctx.sessionID)) return;
			if (this.now() < this.pausedUntil) return;
			const ws = await this.workspace();
			if (!ws) return;
			const g = (await getJSON(
				this.cfg,
				`/api/workspaces/${encodeURIComponent(ws)}/session-grounding?${GROUND_QUERY}`,
				SYSTEM_LOOKUP_MS,
				GROUND_MAX_BYTES,
			)) as GroundingView | undefined;
			if (!g || typeof g !== "object") return;
			const root = await this.rootOf(ws);
			ctx.system = [{ type: "text", text: groundLine(g, ws, root) }, ...ctx.system];
			this.remember(ctx.sessionID);
		} catch (err) {
			// fail open; an unreachable or slow daemon pauses the lookup for a window, as
			// the capturer pauses capture
			this.noteFailure(err);
		}
	}

	// noteFailure pauses the lookup after a timeout or an unreachable daemon, so only
	// the first request of the window pays the timeout.
	private noteFailure(err: unknown): void {
		if (!(err instanceof XmustardHttpError)) return;
		if (err.failure !== "unreachable" && err.failure !== "timeout") return;
		this.pausedUntil = this.now() + CAPTURE_PAUSE_MS;
	}

	private async rootOf(ws: string): Promise<string> {
		const cached = this.roots.get(ws);
		if (cached !== undefined) return cached;
		try {
			const listed = await getJSON(this.cfg, "/api/workspaces", SYSTEM_LOOKUP_MS, 1 << 20);
			for (const w of Array.isArray(listed) ? (listed as Rooted[]) : []) {
				if (w?.workspace_id === ws && typeof w.root_path === "string") {
					this.roots.set(ws, w.root_path);
					return w.root_path;
				}
			}
		} catch {
			// fall through to the id, which still names the workspace
		}
		// the id still names the workspace; a later session retries
		return ws;
	}

	private remember(sessionID: string): void {
		this.seen.delete(sessionID);
		this.seen.set(sessionID, this.now());
		for (const oldest of this.seen.keys()) {
			if (this.seen.size <= MAX_INJECTED_SESSIONS) break;
			this.seen.delete(oldest);
		}
	}
}
