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

import { getJSON } from "./http.ts";
import type { PluginConfig } from "./config.ts";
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
	// the budget's report, present on a budgeted request: a section it reduced to counts
	// reports its signal here (the list's length) instead of in the section
	output_budget?: { signals?: Readonly<Record<string, unknown>> };
}

const count = (n: number | null | undefined): string => (typeof n === "number" ? String(n) : "?");

// signalCount reads a numeric signal the budget reported for a reduced section.
const signalCount = (g: GroundingView, member: string): number | undefined => {
	const v = g.output_budget?.signals?.[member];
	return typeof v === "number" && Number.isFinite(v) ? v : undefined;
};

// groundLine renders ground's summary as the hook does (hooks_routes.go groundLine):
// workspace, root, failed runs with up to five ids, stale memory and pending memory.
export function groundLine(g: GroundingView, workspaceID: string, root: string): string {
	let runs = "?";
	if (Array.isArray(g.recent_failed_runs)) {
		const ids = g.recent_failed_runs;
		runs = String(ids.length);
		if (ids.length > 0) runs += ` (${ids.slice(0, 5).join(", ")})`;
	} else if (typeof g.blocked_by_failing_verification === "boolean") {
		// the budget reduced the runs section to a count: use it rather than "0"
		runs = String(signalCount(g, "recent_failed_runs") ?? (g.blocked_by_failing_verification ? "?" : 0));
	}
	return `${GROUND_PREFIX}workspace ${workspaceID} at ${root}: ${runs} failed run(s), ${count(g.stale_memory ?? signalCount(g, "stale_memory"))} stale memory, ${count(g.pending_for_you ?? signalCount(g, "pending_for_you"))} pending memory await your verification. ` +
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
		} catch {
			// fail open
		}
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
