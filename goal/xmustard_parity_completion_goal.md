> **Superseded.** This goal was never executed. Its live successor is the xMustard parity Command Code hand-off goal of 2026-10-02, kept outside the repository at `.git/xm-parity/goal/xmustard_commandcode_goal.md` in the owner's checkout: this goal's §2 state, executor split and OpenCode channel are stale, while its rules and anti-slop appendix carried forward into that file.

# xMustard parity completion goal (feat/parity-v2 HEAD 5e8cb3a)

**Written:** 2026-09-30 ~03:30 IST, from `feat/parity-v2` at `5e8cb3a` (tip after WS-39 merged; integration tree clean, no `MERGE_HEAD`, no merge lock). **Audience:** two Codex-family executors, **gpt-6-luna** (Luna: writer/builder, well-specified rows) and **gpt-6.1-sol** (Sol: large, cross-cutting and design-first rows, and whatever Luna cannot take). **Owner:** asleep for stretches of the next four days; cleanup session **Sunday 2026-10-04 (IST)**. **Precedence:** the plan's row text wins for scope; this file wins for order, ownership and authority; Part A/B of the appendix (§9) win for review, evidence and the merge gate. Paths are repository-relative unless they start with `/`.

## Read this first

1. You know nothing about this repository except what this file and the repository say. Read this whole file, then `AGENTS.md`, then the plan rows you own, before any write.
2. Never push; never touch `main`, `feat/product-v1`, `release/*`, tags, GitHub releases, or any `gh` write. Only `feat/parity-v2` receives merges, one at a time, under the lock (§3 step 6).
3. Never write the Linux build box's address, hostname, tailnet name or ssh user anywhere. Call it "the Linux build box". A pattern file and hook (§4 rule 2) enforce it.
4. Every number, pass or "done" cites a saved log. No log, no claim. Status words: done, partial, not done, blocked (reason), parked, not run (reason).
5. A workstream merges only after the appendix pipeline (§9 Part B) prints `gate=PASS` and the box gate prints `remote_exit=0` on the merged commit.
6. Do not decide anything in §5. Route around it and put it in your hand-back note.
7. Tier 1 rows (§2.4) are what the owner expects landed or parked-with-record by Saturday 22:00 IST; tier 2 is stretch; tier 3 waits for Sunday.
8. Dogfood xMustard on itself through the scratch API (§9 B6); never against the owner's data dir.
9. If the first-hour smoke test (§0.1) fails, write your hand-back note and stop. No silent fallback to a weaker pipeline.
10. The two-machine rule: no full Go suite, `cargo build` or benchmark on the 8 GB Mac. Box results are the only gate evidence.

## Executor split

| | Luna (`gpt-6-luna`) | Sol (`gpt-6.1-sol`) |
|---|---|---|
| Harness | Codex CLI 0.156.1 (`/opt/homebrew/bin/codex`), model `gpt-6-luna` | OpenCode 2.0.1 (`/opt/homebrew/bin/opencode2`), model `openai/gpt-6.1-sol`. Codex refuses `gpt-6.1-sol` on this account (`400 ... not supported when using Codex with a ChatGPT account`). |
| Reviews the other's work with | `codex exec -m gpt-6-sol` (Codex channels) plus the OpenCode channel | `codex exec -m gpt-6-luna` (Codex channels) plus the OpenCode channel |
| Tier 1 rows | WS-21B, WS-38, WS-32, WS-40c, WS-40d, hygiene H0..H2 | WS-29, WS-37, WS-30, WS-55 design section, hygiene H3 |
| Tier 2 rows | WS-45, WS-46, WS-52, WS-53, WS-59, WS-61, WS-62, WS-48 (Saturday quiet window), WS-60 (only if WS-38 merged by Friday), WS-70 | WS-43, WS-44, WS-55 code (after its section is written), WS-51 |
| Tier 3 (after Sunday) | WS-70 if not done | WS-50, WS-68, WS-49 |
| Never | `diagnostics*.go`, `profile_hook*.go`, `zz_profile_gate_test.go`, WS-47 | same |
| Hand-back file | `goal/handback-luna.md` | `goal/handback-sol.md` |

WIP rule: at most two rows in flight per executor, four in total; finish or park a row before opening a third; one merge at a time.

---

## 0. Orientation

**What xMustard is.** One small local MCP server giving coding agents: what changed (`ground`), the right code (`search`, `explain`, `impact`, `diagnostics`, `why_failed`), and memory another agent has checked (`remember`, `recall`, `verify`). Nine tools, no tenth. Go API (`api-go`, HTTP `127.0.0.1:8042` by default, MCP over Streamable HTTP at `/mcp`, stdio via `xmustard-relay` and `xmustard-mcp`) calls a Rust core (`rust-core`, `xmustard-core`). Governance in SQLite (`govstore`, schema 4), code index in `index.db` plus CSR graph segments (format 2). Web UI removed (2026-12-08); Python backend retired.

**Read in this order.**

1. `AGENTS.md`.
2. `docs/STATUS.md` (v0.1.1 ships; "In progress" is stale about everything merged since 2026-09-28, see §2.1).
3. `docs/plans/2026-09-25-parity-build-plan.md` (the plan). **The plan holds two diverging copies of `### WS-16`..`### WS-34` (lines 729..1711 and 1712..2652 at 5e8cb3a). The first copy is canonical.** Records go under the first `### WS-NN ` heading only; the review script reads the first match. Read the records of WS-35, WS-36, WS-CQ-01, WS-CQ-02, WS-FIX-05, WS-FIX-06, WS-26 and WS-39 to learn the evidence standard.
4. `docs/research/PARITY_REQUIREMENTS_2026-09-25.md` (`PAR-*` rows, §3 constraints, §9 open decisions D-xx, §12 critic).
5. `docs/ARCHITECTURE.md`, `docs/SECURITY.md` (route-gate table is generated by a test), `docs/benchmarks/*.md`.
6. `/Users/for_work/Developer/xMustard/.git/xm-parity/followups.md` (`FU`; 363 lines, ~120 KB, long lines). Per session: `tail -n 40` plus `rg -n 'WS-<id>'` for each row you hold. Append after every merge. Past findings: `.git/xm-parity/findings/`.
7. `/Users/for_work/Developer/xMustard/.git/xm-parity/reports/INTEGRATIONS_COMPARISON_2026-09-28.md` (why WS-40a..d and WS-44 look the way they do).

**Where things live.**

| Thing | Path |
|---|---|
| Integration branch/worktree | `feat/parity-v2` at `/private/tmp/claude-501/xm-wt/integration`; written only in §3 step 6 under the lock |
| Workstream worktrees | `/private/tmp/claude-501/xm-wt/ws-<id>` on `parity/ws-<id>` (lower case: `parity/ws-40c`, `parity/ws-cq-03`) |
| Owner's checkout | `/Users/for_work/Developer/xMustard` on `feat/product-v1`; `main` is `27afb0f`. Do not touch. |
| Durable helpers | `/Users/for_work/Developer/xMustard/.git/xm-parity/xm-remote-check.sh`, `xm-remote-run.sh`, review tooling in `.git/xm-parity/bin/` (§9 B1). The helpers embed the box identity; never copy a line of them anywhere. |
| MCP tool table | `api-go/internal/mcpserver/tool_<name>.go`; schema `schema.go`; caps `api-go/internal/mcpserver/testdata/tools_list_budget.json`; resources `docs_resource.go`, `evidence.go` (there is no `resources.go`) |
| Route gates | `api-go/cmd/xmustard-api/route_gates.go`, per-area `<area>_routes.go`; regenerate `docs/SECURITY.md` with `XMUSTARD_UPDATE_DOCS=1 go test ./cmd/xmustard-api -run TestSecurityDocRouteGateTable` |
| Core call manifest | `rust-core/go-calls.txt` (`internal/rustcore/bridge_test.go` names a missing line) |
| Core dispatch | `rust-core/src/bin/xmustard-core.rs` (table; OneShot vs Resident); heavy table `api-go/internal/rustcore/heavy.go`; worker hints `worker.go` |
| Hook goldens | `integrations/claude-code/testdata/`, `integrations/codex/testdata/golden/` (`XMUSTARD_UPDATE_GOLDEN=1`; a projection change regenerates both) |
| Memory guards | `rust-core/tests/index_build.rs`, `index_query.rs`, `tests/memprobe`; `make check-rss-lines` |
| Budget gate v2 | `scripts/bench/rss_bench_v2.py`, `rss_v2.sh`, ledger `scripts/bench/budget_ledger.json`, `make bench-gate`, `make bench-parity`; fixtures `scripts/bench/parity_fixtures.json` |
| Retrieval gate | `scripts/bench/retrieval_gate.py`, `make bench-retrieval` |
| Eval | `api-go/cmd/xmustard-eval`, `eval/tasks/{parity,memory_lifecycle,aacr,oracles,fixtures,references}` |
| Integrations | `integrations/{claude-code,codex,opencode,pi}` |
| Release machinery | `Makefile` (`release`, `release-sums`, `check-backend`, `check-rss-lines`), `.github/workflows/{check,release}.yml`, `packaging/homebrew/`, `docs/releases/` |

**Gitignore trap.** `.gitignore` has `docs/*`, `docs/plans/*`, `docs/benchmarks/*`, `docs/benchmarks/evidence/*` with per-file re-includes. A new file under `docs/benchmarks/`, `docs/plans/` or `docs/benchmarks/evidence/` is ignored: add it with `git add -f <path>` and confirm with `git ls-files <path>`. WS-39's `docs/benchmarks/2026-09-30-ws39-resolvers.md` is on disk and cited by its record but not tracked at 5e8cb3a (hygiene H0). `goal/` is not ignored. The helpers' rsync excludes `docs/benchmarks/evidence/`; pull box output back with `xm-remote-run.sh -p <relpath>`.

**Machines.** The Mac (8 GB): agents, edits, git, focused single-package tests only. The Linux build box (6 cores, shared, disk fills, lost power twice this week): every build, suite, gate and benchmark, reached only through the helpers. **Box down** (`xm-remote-run.sh <wt> 'true'` fails): no merges, no full suites anywhere; continue with focused package tests (`go test ./internal/<pkg>`), review, triage and records; retry the probe every 30 minutes; note the outage in `FU`. The owner's own message is the only exception.

**Reboot recovery.** Worktrees live under `/private/tmp`, which a reboot wipes (it happened 2026-09-28). If `/private/tmp/claude-501/xm-wt` is gone: `git -C /Users/for_work/Developer/xMustard worktree prune`, then `git worktree add /private/tmp/claude-501/xm-wt/integration feat/parity-v2` and one `worktree add ... parity/ws-<id>` per branch you hold, `mkdir -p /private/tmp/claude-501/nr`, and check the helpers still run (they reference session paths the owner must repoint; if `xm-remote-run.sh <wt> 'true'` fails after a reboot, stop and hand back). Commit WIP on your `parity/ws-*` branch at least hourly (`wip:` prefix; squash before review).

### 0.1 Launch and first-hour smoke test (each executor, before any workstream write)

Each harness must let the executor: edit and commit in its worktree; run the helper scripts (ssh through them, no direct ssh); write under `/Users/for_work/Developer/xMustard/.git/xm-parity/`; run nested `codex exec` and `opencode2 run`; reach `127.0.0.1:8077` and `:8078`. The owner chooses the sandbox and approval settings that grant exactly that (README-owner). Then run, in order, and paste each result into `goal/handback-<executor>.md` under "Smoke test":

1. `git -C /private/tmp/claude-501/xm-wt/integration status --short` (empty), `git -C /private/tmp/claude-501/xm-wt/integration rev-parse --git-path MERGE_HEAD | xargs ls` (absent), `ls -d /private/tmp/claude-501/nr/integration-merge.d` (absent or stale per §3 step 6).
2. `xm-remote-run.sh /private/tmp/claude-501/xm-wt/integration 'true'` prints `remote_exit=0`.
3. `mkdir /Users/for_work/Developer/xMustard/.git/xm-parity/reviews/smoke-<executor> && rmdir` the same.
4. `ls /Users/for_work/Developer/xMustard/.git/xm-parity/bin/` shows `xm-review-run.sh`, `xm-review-gate.py`, `findings.schema.json`; `python3 .../xm-review-gate.py` with no args prints its usage.
5. `xmcall ground '{}'` (§9 B6) against `:8077` answers with a `workspace_id`; `curl -s http://127.0.0.1:8078/api/health` answers (the scratch API, §9 B6).
6. `ls /Users/for_work/Developer/xMustard/.git/xm-parity/leak-patterns.txt` exists (owner creates it; §4 rule 2).

Any failure: write the hand-back note with the failing step and stop. Do not substitute a weaker procedure.

---

## 1. Mission and definition of done

**Mission.** Land the remaining parity workstreams on `feat/parity-v2` with the house evidence standard so the owner can run the Sunday cleanup on a green, reconciled, honest tree, then cut a release and decide the merge to `main`.

**Full parity is done when** (each checkable, each cites its proof):

1. Every `must` row of requirements §4 has a closing workstream whose implementation record names it; every remaining row in §2.3 is merged with a record or parked with a record saying why.
2. WS-50's parity suite has run and its report is committed under `docs/benchmarks/` (with `git add -f`) with raw runs under `docs/benchmarks/evidence/<date>/`: memory-lifecycle suite, context-reduction quality, component benches (retrieval vs peers, impact precision vs LSP/SCIP truth, freshness after edit/rename/delete), footprint comparison, EVAL-05 gate at parity scale on macOS and Linux. Numeric thresholds per capability family are written into WS-50's record before any pass/fail is stated and the owner ratifies them (§5 item 8).
3. The parity-scale budget gate passes: xMustard-owned process tree at or under **95.4 MiB (1e8 bytes) ps-RSS** with the WS-50 fixtures (4 agents over HTTP MCP, watcher on, 2 hot repositories, captures during indexing, 4 worktrees per WS-55), external processes on separate lines. Until then every doc keeps "not a parity claim" as `docs/STATUS.md` does. The CI suite (`make bench-gate`, 60.8..66.6 MiB on v0.1.1) is the regression floor, not the parity gate.
4. Full remote gate green on the tip: `xm-remote-check.sh <integration> all -count=1` prints `remote_exit=0`, `clippy_warnings=<the count measured on the merge base, today 6, never higher>`, `rss_lines=ok`; `make bench-test`, `make bench-retrieval` (21/21 on v0.1.1, must not drop) and `cd integrations/pi && npm ci && npm run check` pass on the box.
5. `tools/list` caps equal measured sizes in `tools_list_budget.json` (no "provisional" wording), lean caps at or below today's (`lean 2025-06-18 agent 8859 B`), MCP `instructions` at or under 1,400 B (today ~1,393).
6. Docs equal code: `docs/STATUS.md`, `docs/ARCHITECTURE.md`, `docs/SECURITY.md`, `docs/FEATURES.md`, `docs/CHANGELOG.md` `[Unreleased]`, `README.md` describe what `feat/parity-v2` ships; every number carries platform and source file.
7. §5's decisions are still open and listed in the hand-back notes.

"Done enough for Sunday" is the smaller bar in §7.1.

---

## 2. Exact current state (5e8cb3a)

### 2.1 Merged into `feat/parity-v2`

Waves 1-2: WS-00 (`w0-*`), 01..26 (WS-26 fully at `aac916b`; only the `backend/data` untracking awaits the owner), 54, 56, 57, 58, 63. Wave 3: WS-27, 28, 31, 33, 34, 35, 36, 39, 40a, 40b, 41, 42, 65, 66. Hygiene: WS-CQ-01, WS-CQ-02, WS-FIX-01..07, REL-011, `main` (`27afb0f`) merged back at `0a0b253`. Released: v0.1.0, v0.1.1. First-parent merges 2026-09-30: WS-41 `f426999`, WS-34 `68324ce`, WS-28 `3e5f242`, WS-39 `5e8cb3a`.

WS-39 merged before the §9 pipeline existed: it has no review directory or findings file, and its record says pyright, jdtls and rust-analyzer were not run (plan line ~2889). B8.1 therefore applies to merges **after** 5e8cb3a; WS-39's leftovers are hygiene H0 and H1.

### 2.2 In flight

Nothing. Before your first write, re-check §0.1 step 1.

### 2.3 Remaining workstreams, dependency-ordered

Size from the plan table (`[..]` = sized here); MiB = plan budget estimate; `depends_on` from the plan plus `FU`. A wave starts when its dependencies are **merged**.

**Wave A (now)**

| WS | Title | Size | MiB | depends_on | Exec | Notes |
|---|---|---|---|---|---|---|
| WS-21B | why_failed command-mode hardening; one env-scrub owner in the Rust core | M go+rust | 0 | WS-21 | Luna | Build the scrub in `rust-core/src/verification.rs` for every `run-*` subcommand, the audit event, refusal tests, and the isolation options **with evidence in the record**. Command mode stays off by default and admin-only (Astra decision B, `FU` line 192). The policy choice (sandbox, allow-list, network-off) is §5 item 11: do not enforce one. Also from `FU` line 193: `toolGates()` maps a multi-route tool to its non-mutating route, so `XMUSTARD_DISABLED_TOOLS` must still refuse the POST via the `Tool` field (test it). |
| WS-29 | Memory scopes, shared collections, grants | L go | 0.5 | WS-19, 20, 09 | Sol | New `grant_routes.go` joins the route list (WS-CQ-01) and the gate table; `xmustard-ops` subcommands as new files. Scope-leak metric 0 feeds WS-50. |
| WS-37 | Static-embedding semantic lane, binary/int8 vectors | L rust | 9 | WS-18 | Sol | Longest build; dependency commit first (licences in the message; model2vec-rs and HF tokenizers are too big, requirements §8). Ships **off**; the flip is §5 item 12. Loaded-lane peak ≤10 MiB on gate v2. Touches `rust-core/src/search.rs` (shared with WS-30/38 via `serve.rs`): sequence merges WS-30 → WS-38 → WS-37, each rebasing on the previous. |
| H0 | Track WS-39's benchmark doc | - | 0 | - | Luna, first | Under the lock: `git add -f docs/benchmarks/2026-09-30-ws39-resolvers.md` on `feat/parity-v2` as `docs(bench): track ws39 measurements`. Then re-measure `tools/list` caps on the box and remove "provisional" from `tools_list_budget.json`'s `about` (the test names the sizes to substitute), one commit `test(mcpserver): measured tools/list caps`. |

**Wave B**

| WS | Title | Size | MiB | depends_on | Exec | Notes |
|---|---|---|---|---|---|---|
| WS-38 | Functional areas, flows, orientation, `search group_by=flow`, MCP resources | M go+rust | 1 | WS-17; open after WS-21B merges | Luna | The plan's `resources.go` predates the code: extend the resource dispatch in `docs_resource.go`/`evidence.go` and record it as a deviation. Instructions sit at ~1,393/1,400 B: reference a resource by replacing text. Lead to verify: `memoryIndex` (`docs_resource.go:128`) calls `Session.RunTool`, while the read-only and `WriteArgs` gates are in `callKnownTool` (`dispatch.go:62-72`); if resources bypass those gates, fix it here with a refusal test, or file it as a blocker in `FU`. Collision: `serve.rs` (WS-30, WS-37), `tool_search.go` (WS-52). |
| WS-32 | Consolidation queue, memory health, skills export, Markdown/git export-import | L go | 1 | WS-27, 19; open after WS-38 opens | Luna | No auto-promotion; git mirror only (D-10). `memories.go`, `skills.go` as new ops files. Export trials only under a temporary `HOME` (§4 rule 5). |
| WS-30 | Cross-workspace query, residency LRU K=1, worktree identity, path rewriting | M go+rust | 0.5 | WS-14, 04; open after WS-29 merges | Sol | Owns the WS-02 × WS-06B wiring (resident worker `Reserve`, recycle hook, `/api/health` worker stats); `XMUSTARD_CORE_WORKER` stays opt-in (§5 item 9). Gate v2 with 2 repositories attached. |
| WS-43 | Opt-in upstream MCP gateway, event hub, memory notifications | L go | 5 | WS-13, 08, 19; after WS-30 merges | Sol | HTTP downstreams preferred; spawned stdio servers are external lines. WS-42's cache and ledger are library-only until this consumes them. |

**Wave C**

| WS | Title | Size | MiB | depends_on | Exec | Notes |
|---|---|---|---|---|---|---|
| WS-40c | Cursor hook client (Rust, ≤2 MiB) and `integrations/cursor` | [M] rust+go | 0 | WS-23, 08 | Luna | Needs `### WS-40c` spec commit first (§3 step 1). No Cursor source is cloned; cite Cursor's hook docs URL and fetch date; mark unverified seams; `failClosed`. Hook-trust trials under a temporary `HOME` only. |
| WS-40d | Letta recipe and capability registry (`ground delivery_capabilities`) | [S] go | 0 | WS-40a, b, c | Luna | Spec commit first. One table entry per client on the WS-FIX-04 shaper registry (`internal/evidence/shapes.go`); derive `hooks.MaxContextChars` (`hooks/claude.go:272`) from `clientPolicies["claude"].ContextChars`. |
| WS-45 | Opt-in LSP pool into explain/impact | M go | 1.5 | WS-36, 10 | Luna | One live server, idle eviction, external line. Does not touch `diagnostics*.go`. |
| WS-46 | SCIP precise-lane ingestion | M rust | 0 | WS-17 | Luna | Indexers external and measured; record their licences. |
| WS-52 | Revision-aware reads, history search, task-shaped retrieval | M go+rust | 1 | WS-18, 27, 35; after WS-38 merges | Luna | Owns the shared signed-cursor helper for recall `r2`/search `s2`. |
| WS-53 | Bounded verification and run-lineage runner | M go | 2 | WS-21, 19 | Luna | No agent loop (D-15). Restart honesty: running → interrupted/failed. |
| WS-44 | Install/doctor/uninstall per client, conformance, ignore/retention config, fixture capture | L go | 0 | WS-40a-d, 23 | Sol | Adopt comparison items 6, 8, 12, 13; fixtures pinned to codex-cli 0.156.1 and OpenCode 2.0.1; reconcile `repo_config_routes.go`. Owns the Pi large-result fixture (WS-24 leftover), WS-75's folded 8-concurrent-client admission test and OCR interop recipe. All install trials under a temporary `HOME`/`XDG_CONFIG_HOME` and a scratch repository. |

**Wave D (Saturday, small rows)**

| WS | Title | Size | depends_on | Exec | Notes |
|---|---|---|---|---|---|
| WS-55 | Worktree overlay index | [L] go+rust | WS-14, 15 | Sol | **Design section first** (Goal, Files, Tests required, Acceptance under `### WS-55`), as WS-63's record did; code only after the section is committed. Acceptance: gate v2, 4 agents in 4 worktrees, ≤95.4 MiB. |
| WS-59 | `impact op=rename\|delete` plans; `search mode=exact\|regex\|text`, `lang` filter | [M] go+rust | WS-17, 18 | Luna | Spec commit first. Advanced arguments only. Beside `path=`, never replacing it (§5 item 3). |
| WS-61 | PageRank repo map fitted to a token budget | [M] rust | WS-14, 17 | Luna | Spec commit first. Via `ground` orientation or `explain(path=".")`. |
| WS-62 | Path-scoped client rule-file export | [S] go | WS-19, 31 | Luna | Spec commit first. Marker-bounded, revision-stamped; temporary `HOME` for trials. |
| WS-51 | Helper-model adapter, optional ONNX sidecar, Needle3 measurement | M go+rust | WS-06, 37 | Sol | Shipped disabled; any remote model needs §5 item 13. |
| WS-60 | Framework entry-point extractors, extra language packs | [L] rust | WS-16, 38 | Luna, only if WS-38 merged by Friday | From design; GitNexus (PolyForm NC) is not read for code. |
| WS-48 | Single config struct | M go | WS-13, 23 | Luna, Saturday 20:00 IST quiet window | Only when nothing touching `main.go` or `*_routes.go` is in flight; merge the same evening or park. |

**Wave E (after Sunday unless everything above merged earlier)**

| WS | Title | depends_on | Exec | Notes |
|---|---|---|---|---|
| WS-50 | Parity suite and final parity-scale gate | WS-37, 40c, 40d, 55 (+ merged 10, 11, 31, 33, 35) | Sol | Thresholds first (§1 item 2). Fixtures Apache/MIT only. Adds a resident-worker scenario to gate v2. Hosted judges need §5 item 13. |
| WS-68 | `impact(op='review')` LLM-free packet | WS-52, 55 (or v1 at HEAD) | Sol | Spec commit first. Packet ≤1.5× raw `-U3` diff bytes. |
| WS-49 | Kernel package extraction, platform behind a build tag | WS-48, 12 | Sol, last, alone on `workspaceops` | Also gates Rust `wiki`/`goal` subcommands. |
| WS-70 | SARIF 2.1.0 export | WS-65, 66 | Luna | Spec commit first. Low priority. |
| WS-47 | Diagnostics deepening | diagnostics session hand-off | nobody | §5 item 7. |

Deferred by the plan: WS-69, WS-73. Folded: WS-64→35, 71→57, 72→05, 74→04/42, 75→44, 76→63. **WS-67 is split, not folded** (plan line 3799): its remaining parts have owners here: verify's subject-conditional `approve` default and refusal of approve for `subject=change` → WS-53; PAR-REV-07 coverage digests and PAR-REV-14 `review.human_approval` on ground → WS-68; `diagnostics(source='review')` → WS-47.

### 2.4 Tiers

- **Tier 1** (attempted, and merged or parked with a record, by Saturday 22:00 IST): H0, WS-21B, WS-29, WS-38, WS-32, WS-30, WS-37, WS-40c, WS-40d, the WS-55 design section, H1..H3.
- **Tier 2** (stretch, in dependency order): WS-43, WS-45, WS-46, WS-52, WS-53, WS-44, WS-59, WS-61, WS-62, WS-51, WS-48, WS-60.
- **Tier 3** (after Sunday): WS-50, WS-68, WS-49, WS-70; WS-47 on the owner's word.

### 2.5 Hygiene rows with an owner

| Id | Item | Owner |
|---|---|---|
| H0 | Track `docs/benchmarks/2026-09-30-ws39-resolvers.md`; measured `tools/list` caps, "provisional" removed | Luna, first |
| H1 | WS-39 EVAL-09: resolver precision vs rust-analyzer / pyright / jdtls on a larger fixture (not measured in its record) | WS-46 (same lane) or the WS-50 component bench |
| H2 | Pi contract sync: recall's Advanced arguments, explain's schema mirror, `max_chars` beyond recall in `integrations/pi/src/tools.ts` | whoever next edits that file; else WS-44 |
| H3 | Ownerless `FU` items: grep `FU` for items with no `WS-` owner and list them in the Sunday section | Sol, Saturday |
| H4 | WS-28 leftovers (`FU` line 363; plan line 1456): `refs_stale` (PAR-RCL-09), `remember(valid_from)` (PAR-PROV-02), seed without a query (PAR-RCL-03), `memory.at_risk` shape → §5 item 14 | owner |
| H5 | WS-57 cross (`FU` 205): `HumanApprovalQueue` duplicate `awaiting_me` view → WS-32; `DescribeRemember` lacks evidence handles (PAR-PROV-04) → WS-31 follow-up inside WS-32 | Luna via WS-32 |
| H6 | WS-FIX-06 minors (`FU` 266): release-only RSS lines not in any automated gate; memprobe all-or-nothing needs `peaks.rss>0` asserts | Sunday §7.2 item 3 |
| H7 | WS-CQ-03 dense functions (WS-CQ-02 record line 3788) and `TestPorcelainV2Records` bug | Sunday §7.2 item 1; Luna writes the `### WS-CQ-03` section on Saturday if free |
| H8 | rustfmt flags at 5e8cb3a: `rust-core/src/index/watch.rs`, `run_wrapper.rs`, `syntaxcheck.rs` | Sunday §7.2 item 2 |

---

## 3. The work loop, per workstream

Run every step; skipping one and saying so is acceptable, skipping silently is not.

1. **Reground.** `FU` tail and your rows' lines; §0.1 step 1; box probe; the plan row. **Spec-only commit** when the row has no `### WS-<id> ` heading or is a one-liner (40c, 40d, 55, 59, 60, 61, 62, 68, 70, CQ-03): add the section with Goal, Requirements, Files, Tests required, Acceptance taken from the plan's Correction or table text, as `docs(plan): WS-<id> section`, on your branch, before round 1 (the review script refuses an empty section).
2. **Worktree.** `git -C /Users/for_work/Developer/xMustard worktree add /private/tmp/claude-501/xm-wt/ws-<id> -b parity/ws-<id> feat/parity-v2`. One id per worktree; if it exists with commits from a stopped agent (`FU` says), continue from it.
3. **Build to the row**: Goal, Requirements, Files, New modules, Tests required, Acceptance, Collision risk, Corrections, `FU` cross notes. Dependency additions in a separate first commit with licences in the message and `go mod tidy`. `main.go` diffs 1-3 lines; routes in `<area>_routes.go` plus the route list and gate table; core subcommands add a dispatch entry, a `go-calls.txt` line, a heavy row if heavy, a worker hint if one-shot. New docs under `docs/` with `git add -f`.
4. **Gate on the box, on the exact commit.** Focused runs: `xm-remote-run.sh [-p path] <wt> '<command>'` (build the release core in the command after a Rust change). Full gate before review and before merge: `xm-remote-check.sh <wt> all -count=1` → `remote_exit=0`, `clippy_warnings=<merge-base count, ≤6>`, `rss_lines=ok`. Where touched: review-tagged checks (`go vet -tags review ./cmd/xmustard-ops/ ./internal/workspaceops/ && go test -tags review -run 'Review|Merge' ...`), Pi (`npm ci && npm run check`; box node at `~/xm-toolchain/node`), `make bench-test`, `make bench-retrieval`, and for resident-affecting work `make bench-gate WORKSTREAM=ws-<id> BASELINE=<merge-base>`. Save every log whole (`> "$LOG" 2>&1`); never pipe through `head`/`tail` first.
5. **Review: the appendix pipeline (§9 B2..B5).** The other executor is the reviewer; the review round runs `xm-review-run.sh`, the author runs the slop self-audit (A-S) and keeps `dogfood.md`, the reviewer writes `reviewer.txt` and `triage.json`, and `xm-review-gate.py` must print `gate=PASS`. Two rounds maximum; a second round ending with an open blocker/major parks the row (B5). The findings ledger of the last round is copied to `.git/xm-parity/findings/ws<id>-findings.json`.
6. **Merge recheck and merge, one at a time.**
   - Run the long branch gate (step 4) **before** taking the lock.
   - Lock: `L=/private/tmp/claude-501/nr/integration-merge.d; mkdir "$L"` then write `owner=<executor>`, `ws=WS-<id>`, `started=<utc>` into `$L/info` and `touch $L/heartbeat` every 10 minutes while you hold it. A lock is stale only when `heartbeat` is older than 30 minutes **and** the integration tree has no `MERGE_HEAD`; log a takeover in `FU`. Every write to the integration tree (merges, record-only commits, hand-back updates, H0) takes the lock.
   - Merge `feat/parity-v2` into your branch; resolve semantically (a compiling merge can drop a `switch` case another row added: WS-36 lost its explain/search dispatch to WS-CQ-01 that way). Then the **merge recheck** (not a review round): full box gate on the merge commit; `git diff <reviewed HD> <merge commit> -- <files your branch touched>` read for dropped cases; re-measured `tools/list` caps; regenerated `docs/SECURITY.md` table, both hook golden sets and `go-calls.txt` where applicable; result written to `$R/merge-recheck.md` of the last round. New behaviour found here is a round, not a recheck.
   - In the integration worktree: `git merge --no-ff parity/ws-<id> -m "merge: parity/ws-<id> into feat/parity-v2"`; full box gate on the tip if not a fast-forward of the gated commit. Release the lock (`rm -r "$L"`). Only `feat/parity-v2` receives merges.
7. **Record.** Under the canonical `### WS-<id>` section: `**Implementation record (branch parity/ws-<id>, <date>).**` with bullets in house order: *what was built* (per deliverable, file by file), *measured* (numbers with platform, load, command, log path), *deviations* (numbered, with reasons), *review round N* (each triage id and its closure; the round directory; the `gate=PASS` line), *merge recheck*, *merges*, *checks* (exact commands and outcomes, including what did not run and why), *follow-ups* (proposed owner). Then `FU`: `## <date> — WS-<id> merged (<sha>)` plus cross notes. Record on the branch before the merge where possible; a record-only commit on `feat/parity-v2` (`docs(plan): record ...`, under the lock) is acceptable.
8. **Hand-back note** `goal/handback-<executor>.md` (§8), created in your worktree, merged with your first merge, updated by record-only commits under the lock.

---

## 4. Hard rules

Process and authority:

1. **Never push; never touch `main`, `feat/product-v1`, `release/*`, tags, GitHub releases; no `gh pr create`, `gh release`, or any `gh` write.** Green tests and agent votes do not authorize a merge to `main`.
2. **No box address, hostname, tailnet name, ssh user or credential in any committed file, record, log excerpt, review file or commit message.** The owner keeps the four strings in `/Users/for_work/Developer/xMustard/.git/xm-parity/leak-patterns.txt` (uncommitted) and installs `.git/hooks/pre-commit` (shared by every worktree) that refuses a staged diff matching it and prints only a count (text in README-owner). S11 and the gate read the same file. Never open, print or quote the pattern file or the helper scripts.
3. **The integration tree is written only in step 6 under the lock.** Never edit `diagnostics*.go`, `profile_hook*.go`, `zz_profile_gate_test.go` or the diagnostics tests. Never delete or reset another workstream's worktree or branch; never rewrite shared history.
4. **No destructive git** on anything you did not create this session: no `reset --hard`, `clean -fdx`, `branch -D`, `checkout -- .`; `git merge --abort` only for a merge you started. Preserve the owner's uncommitted changes wherever found; note them in `FU`.
5. **Real client configurations and repositories are off limits.** Every install, export, hook-trust or `mcp-config` trial (WS-32, 40c, 44, 62) runs with a temporary `HOME` and `XDG_CONFIG_HOME` and inside a scratch git repository; never against `~/.codex`, `~/.config/opencode2`, `~/.claude`, `~/.cursor` or the owner's checkout; never answer a trust or consent prompt on the owner's clients.
6. **Pacing.** At most 4 LLM processes at once in total (2 executors + at most 1 review script + 1 bounded Astra call, never sub-agents); no fan-out. Check your harness's usage indicator before each review round and before taking the lock; do not start a merge below the headroom the owner sets (README-owner). On a rate limit or `429`: abort your own merge only (`git merge --abort`), release the lock, write the hand-back note, stop.

Security and correctness:

7. **Security guards are explicit and fail closed**: auth and role checks, the distinct-verifier rule, path confinement (`ConfineWorkspacePath`, `safepath`), secret-path refusal (`secretpath`, the redact denylist), registration-root re-verification, injection admission (`AdmitMemory`), read-only mode, the route gate table. Guard clauses stay guard clauses; never folded into a table. A route without a gate row panics the mux by design. Anything that executes repository code stays operator-opt-in and admin-only.
8. **Budget line: xMustard-owned process tree ≤95.4 MiB.** Resident-affecting changes attach a gate v2 run; `budget_ledger.json` changes need the owner's label (propose the delta in the record, never edit the ledger). Each component keeps its steady/peak line in `api-go/internal/budget/governor.go`. Heavy work through the heavy slot; nothing proportional to repository size in a heap; pread over mmap.
9. **`tools/list` has no byte headroom.** Caps equal measured sizes; every new argument is Advanced (documented at `xmustard://docs/tools`, absent from the lean schema); lean caps only go down; `instructions` text is replaced, not extended. Argument errors are `isError` results with a hint; unknown tools are `-32602`.
10. **Patterns over branching**: closed sets get a `switch`/`match` or a table; repeated shapes one renderer; adding a client, tool, reducer, event or subcommand is one table entry. No if/else-if ladder of four or more; no run of four consecutive `if`s on one subject. No tables for two or three cases, no single-implementation interfaces; rule 7 wins.
11. **Nine tools.** No tenth (D-07 needs owner approval); new capability goes behind Advanced arguments or MCP resources.
12. **Licensing.** Apache-2.0 ports keep SPDX headers and are in `NOTICE`; nothing from GitNexus (PolyForm NC); fixtures Apache/MIT only; every new dependency's licence in its commit message. Sending diffs to a third-party model (the OpenCode channel's default `zai-coding-plan/glm-5.3`, WS-50 judges, WS-51 helpers) needs §5 item 13.
13. **Two-machine discipline** (§0).
14. **Branch binaries never touch `~/.xmustard-eval`** (schema 4 / CSR 2 would break the owner's v0.1.1 install): scratch data dir `/Users/for_work/.xm-parity-scratch/data`, scratch ports.

Anti-slop (checked by the appendix Part A; the reviewer rejects violations):

15. No claim without evidence you produced; numbers carry platform, load and log path; "not run: <reason>" where something did not run.
16. No filler: no comment that restates code; no "enhanced", "robust", "comprehensive", "seamless", "leverage", "utilize", "ensure" in prose; no summary paragraphs; no emoji; no exclamation marks; plain present tense; docs describe what ships.
17. No dead weight: no `TODO` without an owner and a `FU` line; no unused parameters, exports or flags "for later"; no swallowed errors; no `context.Background()` on a request path; no new `unwrap()` outside tests; no new env variable without a WS-48 config-struct note and a docs mention.
18. Tests assert what their names claim (mutation-proven, A4); a test pinning a pre-existing bug says so; security guards tested on the refusal path; goldens generated on the unrefactored base first; load-sensitive assertions dual-bound (WS-FIX-06) and Linux-gated where macOS differs.
19. No scope creep: the row's Files list plus what the record justifies file by file; out-of-scope bugs go to `FU` with a proposed owner unless the fix is one tested line.
20. No invented ids, paths or shas: `grep`/`git log` first.

---

## 5. Open owner decisions (executors must not decide)

Record any pressure to decide one as a `FU` line and a hand-back item, then route around it.

| # | Decision | Recorded at | Meanwhile |
|---|---|---|---|
| 1 | WS-26 untracking of the 80 `backend/data` runtime files (`git rm --cached`; script in the WS-26 record and the plan's `#!/bin/sh` packet) | plan WS-26 record; `FU` "WS-26 decision"; `docs/STATUS.md` "Tracked runtime data" | nothing: do not run it, add files there, or change the ignore rule |
| 2 | Mixed-licence posture: `internal/anchor` (Apache-2.0, OCR port) and `internal/dedupe/minhash.go` (Apache-2.0, Graphiti port) link into default binaries since WS-27 | `FU` 2026-09-28; `docs/STATUS.md` "License" | keep SPDX and NOTICE current; no build-tag moves |
| 3 | `impact path=` absorption into impact v2 (legacy lexical walk vs `symbol=<file>` tiers) | WS-35 and WS-FIX-05 records; `FU` WS-35 cross | keep both forms and their caps; WS-59 adds beside them |
| 4 | DiffSHA256 attestation staleness after `internal/gitdiff` pinned diff arguments (WS-57/66 attestations) | `FU` WS-35 cross; WS-57/66 records | no hash-rewriting migration; WS-70 exports what is stored |
| 5 | Schema 4 / CSR format 2 upgrade notes and the next version number (0.1.2 vs 0.2.0) | `FU` REL-011; `docs/CHANGELOG.md` `[Unreleased]`; `docs/STATUS.md` "Upgrading" | keep `[Unreleased]` accurate; new migrations take the next number; never renumber |
| 6 | Re-baseline tool for even-depth memories promoted under v0.1.0 (fd-reuse bug fixed in WS-23 `7d380c4`) | `docs/STATUS.md` "Upgrading from v0.1.0"; `FU` "Release open items" | no migration; an ops-subcommand proposal in the hand-back is welcome |
| 7 | WS-47 start and any edit to `diagnostics*.go` | plan WS-47; requirements §12.3 | nothing |
| 8 | WS-50 numeric parity thresholds; GitNexus as a comparator arm; any "parity" wording in README/STATUS | plan "Execution decisions"; requirements §12.3 | propose thresholds with evidence; keep "not a parity claim" |
| 9 | `XMUSTARD_CORE_WORKER` default-on; `/api/health` budget-block visibility for scoped tokens; PAR-SEC-04 whether the index writer skips secret-path files entirely | `FU` WS-02, WS-06 × WS-04, WS-18 cross (d) | WS-30 builds the wiring; flag stays opt-in |
| 10 | Budget-ledger changes and releases (tag, publish, formula bump, push) | CI label rule (WS-10); WS-26 record | prepare, never execute |
| 11 | **WS-21B trust policy**: which isolation (namespaces / `sandbox-exec` / operator allow-list / network-off) is enforced when command mode is enabled | plan WS-21B Goal; `FU` 192 | build scrub, audit event, refusals, and the options with evidence; `docs/SECURITY.md` keeps "not a sandbox" until the owner picks |
| 12 | **WS-37 default-on** (D-05) | requirements §9 D-05 | ships off; propose the flip in the hand-back with retrieval-gate and RSS evidence |
| 13 | **Third-party models**: the OpenCode review channel's default `zai-coding-plan/glm-5.3` receives whole diffs; WS-50 hosted judges and WS-51 helper models (D-19) | this file; requirements D-19 | use the channel as configured unless the owner changes `XM_OPENCODE_REVIEW_MODEL`; no other remote model |
| 14 | WS-28 leftovers (H4): `refs_stale`, `remember(valid_from)`, seed without a query, `memory.at_risk` shape | plan line 1456; `FU` 363 | nothing |
| 15 | Executors' harness sandbox/approval settings and the usage headroom below which no merge starts | README-owner | run the §0.1 smoke test; stop on failure |

---

## 6. Cadence through Saturday (owner time IST; today is Wednesday 2026-09-30)

Do not wait for the owner to start the next row; do stop at a §5 decision.

- **Wednesday (remainder).** Both: §0.1 smoke test, hand-back skeletons. Luna: H0 (under the lock), open WS-21B. Sol: open WS-29 and WS-37's dependency commit and loader. No merges tonight except H0.
- **Thursday 2026-10-01.** Merge WS-21B and WS-29 (each after `gate=PASS`, merge recheck, full box gate). Luna opens WS-38, then WS-32. Sol opens WS-30 after WS-29 merges; WS-37 continues. Caps re-measured after each merge; `FU` updated.
- **Friday 2026-10-02.** Merge WS-38, WS-30, WS-32, and WS-37 if its retrieval-gate evidence and the ≤10 MiB lane line are in (order: WS-30 → WS-38 → WS-37 on `serve.rs`/`search.rs`). Luna opens WS-40c (spec commit first) and WS-45; Sol opens WS-43. WS-52 and WS-46 queue behind WS-38 for Luna.
- **Saturday 2026-10-03.** Merge WS-40c, WS-45, WS-43, then WS-40d, WS-46/52/53 as they clear. Sol writes the WS-55 section, opens WS-44 once WS-40d is in, runs H3. Small rows only with a free slot and a green gate. **20:00 IST**: WS-48 quiet window. **22:00 IST: freeze.** No merges after this. Final full gate on the tip, `make bench-gate`, `make bench-retrieval`, Pi check, the parity re-check (§9 B7) on the frozen tip, all logs saved; `FU` hand-off section; hand-back notes final; every unmerged branch parked (§7.1 item 3).
- **Sunday 2026-10-04.** Cleanup session (owner with a Claude session). Executors merge nothing unless the owner asks in their own message. After Sunday: tier 3 in the order WS-50, WS-68, WS-49, WS-70.

Pacing: one clean merge beats two rushed ones. A second failed review parks the row; take the next one.

---

## 7. Sunday cleanup

### 7.1 "Done enough for Sunday" (the executors' bar, by Saturday 22:00 IST)

1. `feat/parity-v2` tip green: `xm-remote-check.sh <integration> all -count=1` → `remote_exit=0`, `clippy_warnings=<base count, ≤6>`, `rss_lines=ok`; `make bench-gate` (CI suite) PASS ≤95.4 MiB with the report saved; `make bench-retrieval` ≥21/21; Pi `npm run check` green; `gofmt -l api-go` empty and `cargo fmt --check -- -l` lists only H8's three files.
2. Integration tree clean: no `MERGE_HEAD`, no lock, no untracked files, no `bench-out/` committed; `git log --first-parent --oneline 5e8cb3a..HEAD` shows only `merge: parity/ws-<id> into feat/parity-v2`, `docs(...)`, `test(mcpserver): measured tools/list caps` and record-only commits.
3. Every row you started is merged with its record, or parked: committed on its branch, worktree kept, a `**PARKED (<date>).**` bullet under its plan section with the last sha, what works, what does not, the last round's `triage.json` path and open blocker/major ids, and the exact next step.
4. `tools_list_budget.json` caps equal measured sizes; no "provisional" wording (H0).
5. `docs/SECURITY.md` table regenerated; both hook golden sets current; `go-calls.txt` current; `docs/CHANGELOG.md` `[Unreleased]` has one line per merged row; every new `docs/` file is in `git ls-files`.
6. Every merge after 5e8cb3a has a review directory whose last round printed `gate=PASS`, a findings file in `.git/xm-parity/findings/`, `slop-audit.md`, `dogfood.md`, `merge-recheck.md`, and its record names the directory.
7. One parity re-check (§9 B7) on the frozen tip with `matrix.md` for OpenCodeReview, OpenCode, Codex, Claude Code and Pi.
8. `FU` has a dated section per merge and a final `## <date> — hand-off to Sunday cleanup` listing: merged, parked, decisions needed (§5 plus new), flaky tests (name, package, count/total, load), deferred minors by id, `dogfood:` lines not acted on, parity rows still open, ownerless items (H3), exact log paths.
9. `goal/handback-luna.md` and `goal/handback-sol.md` on `feat/parity-v2` and consistent with `FU`.

### 7.2 Sunday checklist (the cleanup session performs; executors prepare)

1. **WS-CQ-03** (H7): write the section from the WS-CQ-02 *Follow-ups* bullet; goldens first (`evidence/corpus_golden_test.go` method); then `buildProjectServiceGraph` (498 lines; own golden fixtures for shared-scope, ambiguous and multi-owner proxy paths), `buildContextRetrievalLedger` (22 ifs / 213 lines), `readSection` in `internal/evidence/reduce_read.go` (21/151), `ListIssues` (21/125), `scoreIssueQualityRecord` (20/117), redact's `window` (24/169; security-sensitive, own review), the Rust `index/mod.rs` `incremental()` classify loop, the `TestPorcelainV2Records` bug (rename records take the old path; paths with spaces split). Re-run the 2026-09-28 ladder scan (chains ≥4: Go 0, Rust 0; same-subject runs 1) and record before/after.
2. **Formatting** (H8): `cargo fmt` on the three flagged files and `gofmt -l api-go` empty, in logic-free commits (WS-26 precedent); add `cargo fmt --check` and `gofmt -l` to `make check-backend` and the box's `remote-body.sh`.
3. **Flaky tests** (`FU` list + H6): `cmd/xmustard-mcp` `TestCancellationServiceableUnderPoolSaturation` (1-2/6 on macOS); `cmd/xmustard-api` `TestHealthFullViewIsForOperatorsOnly`; `cmd/xmustard-hook` `TestCodexEventWithAWorkspacePin`; `TestExplainPagesADirectory` and `TestSymbolNavigationRoutes` under load; `index_query::resident_rss_on_a_100k_symbol_resolved_graph_stays_within_the_line` (294 s loaded vs 114 s solo); `index_build::build_of_5000_files_has_no_file_cap_and_peaks_under_25_mib` at its release line (+12.9..13.4 vs 15 MiB); the unnamed `cmd/xmustard-api` failure in `/private/tmp/claude-501/mergeback-gate.log`; the `-race` allocation tests no gate runs; `TestExpanding16MiBOriginalSpawnsNoProcessPerPage` (confirm WS-FIX-02 held); release-only RSS lines into CI; memprobe `peaks.rss>0` asserts. Each: `-count=20` on the box, fix the cause or bound the assertion (WS-FIX-06 style); no retry or longer timeout without a measured reason. Document the `-p 2`/isolation rule for loaded hosts in `AGENTS.md`.
4. **Docs reconciliation.** `docs/STATUS.md`: "In progress" lists exactly what merged after v0.1.1 (WS-35, 27, 28, 31, 33, 34, 36, 39, 40a, 40b, 41, 42, 65, 66, CQ-01, CQ-02, FIX-07, this week's), "On workstream branches" only parked rows, "Known limits" minus fixed ones plus new ones from records, "Measured" with this week's numbers and sources. `docs/ARCHITECTURE.md`: rows for new packages (`gateway`, `events`, `adapters`, `conformance`, `helper`, `kernel` if landed). `docs/SECURITY.md` prose for new guards. `docs/FEATURES.md`, `docs/README.md`, `docs/CHANGELOG.md`, `README.md` (no WS jargon; storefront style of 2026-09-28). Apply `/Users/for_work/Developer/xMustard/.git/xm-parity/docs-stray-code-comments.patch` if it still applies. Every number: platform and source.
5. **Release prep (prepare; the owner cuts).** Version per §5 item 5. On the box at the chosen sha: `cargo build --release --locked`, `make check-backend`, `make bench-test`, `make bench-retrieval`, `make bench-gate`, Pi check, `make release VERSION=vX.Y.Z` dry run (6 binaries, byte-identical on a second run). `docs/releases/vX.Y.Z.md` from `[Unreleased]` with upgrade notes: `xmustard-ops store backup` first, schema 4, CSR 2 (v1 segments read through the legacy graph until the next `index update`), even-depth memories, integration install state, glibc floor (2.34 measured on the v0.1.1 Linux archive; docs say 2.35+). Pre-push leak scan with the pattern file. Then the owner: fast-forward `main`, tag, draft release, verify assets, publish, `sh packaging/homebrew/bump.sh`, merge back, update `~/.xmustard-eval`, watch CI after the push.
6. **Owner decisions**: walk §5; anything decided gets a `FU` line and, where it changes code, a row or a fix branch from `feat/parity-v2`.
7. **Review tooling**: OCR's LLM provider is configured (§9 B11; no action needed); decide whether to rerun `ocr review` over the week's ranges; set the Claude Code plugin `author` so `claude plugin validate --strict` passes; decide whether `xm-review-run.sh`, `xm-review-gate.py`, `findings.schema.json` move into the repository (`scripts/review/`) and CI; whether `gpt-6.1-sol` becomes usable in Codex; how an OpenCode-hosted executor gets xMustard's MCP tools by configuration instead of `xmcall`.
8. **Deferred minors and dogfood lines** from the `FU` hand-off section, by id.

### 7.3 What the cleanup session verifies (prepare for it)

- `git -C <integration> status --short` empty; `git log --first-parent --oneline 5e8cb3a..HEAD` matches 7.1 item 2.
- Every `merge:` commit since 5e8cb3a has a plan record, a `FU` section, a review directory with `gate=PASS`, and a *checks* bullet naming a `remote_exit=0` run on the merged sha (or the box-down statement).
- `rg -c -F -f .git/xm-parity/leak-patterns.txt` over `docs goal api-go rust-core integrations scripts .github packaging` prints 0 for every file.
- `go test ./internal/mcpserver -run TestToolsListStaysWithinByteCaps` passes with no "provisional" in `tools_list_budget.json`.
- `XMUSTARD_UPDATE_DOCS=1` regeneration of `docs/SECURITY.md` and `XMUSTARD_UPDATE_GOLDEN=1` for both hook suites produce no diff.
- `scripts/bench/budget_ledger.json` unchanged from 5e8cb3a unless owner-labelled; every resident-affecting record carries a gate v2 number with its report path.
- "Not a parity claim" intact in `docs/STATUS.md`.
- Both hand-back notes exist and agree with `FU`.

---

## 8. Hand-back note template (`goal/handback-<executor>.md`, ≤120 lines, facts with paths)

```
# Hand-back: <executor>, <date>

## Smoke test (§0.1 steps 1-6, each with its output line)
## Merged (sha, gate log path, review dir, record line)
## Parked (branch, last sha, why, triage.json path, open ids, next step)
## Decisions I need from the owner (§5 item or new; one line each)
## Flaky or load-sensitive tests I saw (test, package, count/total, box load)
## Dogfood findings not yet in FU (call, bytes, expected)
## What I would do next, in order
## Corrections to this goal file (anything wrong or stale, with evidence)
```

---

## 9. Appendix: anti-slop rules and mandatory review tooling

Written 2026-09-30 against `feat/parity-v2` at `5e8cb3a`. This appendix is the checkable form of §4 rules 15-20 and of §3 steps 4, 5 and 7. It wins for review, evidence and the merge gate; the main text wins for order, ownership and authority.

Tools on this Mac, measured 2026-09-30:

| Tool | Version / path | State |
|---|---|---|
| OpenCodeReview | `ocr` 1.12.9 (`bccbc15`) at `/Users/for_work/.local/bin/ocr` | Delegate mode works. LLM mode works on the owner's Mac since 2026-09-30 through the model proxy (B11): default provider `codex-luna` (`gpt-6-luna`, low effort); `ocr llm test` exits 0 and a bounded smoke `ocr review -c b1b7e67 --effort low` finished in about 28 s. OCR is deterministic scaffolding, so Luna is enough; no Claude model is needed or available on that route. |
| OpenCode | `opencode2` 2.0.1 at `/opt/homebrew/bin/opencode2` | `run --agent plan -m <model> --format json --file <patch>` works. No `review` subcommand; whether `run "/review"` applies the built-in template is unverified. `openai/gpt-6.1-sol` answers here. |
| Codex | codex-cli 0.156.1 at `/opt/homebrew/bin/codex` (use the absolute path; a cmux shim may shadow it) | `exec review --base` and `exec --output-schema` work. `gpt-6-luna`, `gpt-6-sol` answer. `gpt-6.1-sol` is refused. |
| Claude Code | `claude` 2.1.284 | `claude plugin validate` works; used as a validator only. |
| xMustard MCP | v0.1.1 at `/Users/for_work/.xmustard-eval/bin/xmustard-mcp`; owner's API on `127.0.0.1:8077` | Configured in Codex (`codex mcp list` shows `xmustard`). Not configured in OpenCode. Executors treat `:8077` as **read-only** (B6). |
| Static checks | `gofmt`, `rustfmt`/`cargo fmt`, `rg`, `jq`, `go` 1.26.1 | Present. `golangci-lint`, `staticcheck`, `deadcode`, `ast-grep`, `shellcheck`, `semgrep` are **not installed**; never claim their results. |

Raw evidence for the "verified" statements below: `/Users/for_work/Developer/xMustard/.git/xm-parity/reports/goal-2026-09-30-evidence/` (copied from the session scratchpad by the owner; README-owner). Gate v2 scenarios: `gate-v2-test/` there.

Terms: **Author** = the executor that wrote the change; **Reviewer** = the other executor. `WT` = `/private/tmp/claude-501/xm-wt/ws-<id>`; `MB` = `git -C $WT merge-base feat/parity-v2 HEAD`; `HD` = `git -C $WT rev-parse HEAD`; `R` = `/Users/for_work/Developer/xMustard/.git/xm-parity/reviews/ws-<id>/r<N>/` (under `.git/`, never committed; round numbers never repeat); `FU` as above; `LP` = `/Users/for_work/Developer/xMustard/.git/xm-parity/leak-patterns.txt`.

### Part A. Anti-slop rules

Each rule says what is forbidden and how it is checked. A rule with a command is checked by pasting the command and its complete output into `$R/slop-audit.md` (A-S). The reviewer rejects on any failure (A-R).

**A1. Evidence and numbers.**
1. Every number in a record, `docs/STATUS.md`, `docs/benchmarks/`, a commit message or a hand-back note comes from a command you ran, and the text names the command and the log holding its complete output. A number no log contains is fabricated.
2. Logs are complete: `> "$LOG" 2>&1`, grep afterwards. Never pipe a test, gate or benchmark through `head`, `tail`, `cut` or `grep` before saving (2026-09-29: a `| tail -40` kept one of ~14 Rust test binaries' results). Exit code from the command, not the pipe.
3. Summaries computed from the saved log, command shown: Go `rg -c '^ok\s' "$LOG"` and `rg -n '^(--- FAIL|FAIL\s|panic:)' "$LOG"` (nothing); Rust `rg -n '^test result:' "$LOG"` (all `ok.`, `0 failed`) and `rg -n 'FAILED|panicked' "$LOG"` (nothing); box gate `rg -n '^(clippy_warnings|rss_lines|remote_exit)=' "$LOG"` showing the merge-base clippy count (≤6, measured on `MB` and cited), `rss_lines=ok`, `remote_exit=0`.
4. A skipped test is not a pass. `TestCodexHooksEndToEnd` and `TestCodexHooksTrustAgainstTheInstalledCodex` skip without `XMUSTARD_CODEX_BIN` (and `node`) (`api-go/cmd/xmustard-api/hooks_codex_test.go:272-278`, `api-go/cmd/xmustard-ops/codex_hooks_test.go:274-276`). A cited test needs a `-v` log with `--- PASS: <name>` and a pasted `rg -n -- '--- SKIP' "$LOG"`.
5. Load and platform with every timing and memory number: Mac or box, `uptime` load average, release or debug binary.
6. Spot check: the reviewer picks five numbers from the record and runs `rg -F '<raw logged string>' <log>` for each (S13 lists the raw string beside any converted figure). One miss rejects the record.

**A2. Completion claims.** "Done", "merged", "passes", "fixed", "verified" appear only next to the output showing it (`remote_exit=0` with log path, `gate=PASS`, the merge sha). Status words: done, partial, not done, blocked (reason), parked, not run (reason). A deviation from the row is a numbered deviation with a reason, never folded into "what was built".

**A3. No stubs counted as done.** No `TODO`, `FIXME`, `XXX`, `HACK`, `unimplemented!`, `todo!()`, `panic("not implemented")`, placeholder returns or "for now" paths in a diff that claims a deliverable; no function returning a constant where computation is asked, no handler returning 200 with an empty body, no flag that parses and does nothing. A `TODO` that must stay names a `WS-NN` owner and has a `FU` line; the deliverable is then partial. Check: S1.

**A4. Tests.**
1. Every new test asserts what its name claims and fails when it breaks. The author proves it with one mutation per new test (or per table): change one implementation line, run the focused test, paste the `FAIL` line, restore with `git checkout -- <file>` **only on a tree `git status --short` showed clean before the mutation**, paste the clean status after. A test that survives its mutation is a finding. The reviewer reruns two sampled mutations and pastes their `FAIL` lines into `triage.json`'s `evidence`.
2. No test mirrors the implementation: expected values are literals or come from an independent oracle (recorded fixture, golden generated on the unchanged base, reference implementation).
3. No test that asserts nothing ("did not panic", `err == nil` unless the name says so; `t.Log` in place of `t.Error`; assertions inside a branch the fixture never takes).
4. Security guards are tested on the refusal path.
5. Goldens regenerate only with the documented variable, and the record says which goldens changed and why each change is intended. Regenerating a golden to make a failing test pass without that sentence is a blocker.
6. Load-sensitive assertions follow WS-FIX-06; no raised timeout or added retry without a measured reason.
7. Check: S5 (gate-enforced: each S5 test needs a mutation row).

**A5. Comments.** No comment narrating the code or its editing history ("Now we", "First,", "Step 3", "This function", "Added", "Changed", "Updated", "Fixed", "New:", "as requested", "per review"). Doc comments on exported identifiers and non-obvious invariants are house style and stay. Check: S2, S3.

**A6. No duplicate helpers.** Before adding a function, type or package: xMustard `search` (B6) and `rg -n 'func (\([^)]*\) )?<Name>\b' api-go` (or the Rust/TS equivalent), both pasted in `dogfood.md`. Existing helpers: `internal/gitdiff` (diff arguments, scrubbed git env), `safepath`/`ConfineWorkspacePath`, `transport.ValidWorkspaceID`, `evidence.CapBytes`, `internal/anchor`, `internal/review`, the shaper registry in `internal/evidence`, MCP resources in `docs_resource.go`/`evidence.go`. A second copy is a major. No single-implementation interface, no two-or-three-case table, no renaming wrapper. Check: S6.

**A7. No dead flags or speculative config.** Every new CLI flag, env variable, config key or JSON field is (a) read on a non-test path, (b) exercised by a test, (c) documented where users look (`README.md`, `docs/SECURITY.md`, the MCP docs resource, or the ops `usage:` string), (d) named in the row or justified in the record. New env variables also carry the WS-48 note. Check: S7.

**A8. Docs match shipped code.** A doc line describes what `feat/parity-v2` does at the commit adding it; planned behaviour is written as planned with its `WS-NN`, or not at all. Every changed behaviour sentence maps to a test or command in the record's *checks*. README stays free of workstream jargon; "not a parity claim" stays. Check: S8.

**A9. Scope.** The diff touches the row's Files list, its tests and fixtures, the plan record; every other file gets one line in the record (path, why). No drive-by reformatting, no renames outside the row, no dependency bumps inside a feature commit. Check: S9.

**A10. Idiom and style.** Match the surrounding code (`%w` wrapping where callers use `errors.Is/As`, table-driven tests where the package uses them, existing route/gate/dispatch tables). Patterns over branching (§4 rule 10); guard clauses stay. `gofmt` clean on changed Go files; `cargo fmt --check` adds no newly flagged file beyond H8's three. Check: S4, S12.

**A11. Small, reviewable commits.** Each commit compiles, passes its focused tests, and does one thing (dependency, behaviour-free refactor proven by goldens, feature, fix per round, record). A commit adding more than 800 non-test, non-fixture, non-doc lines says in its body why it could not be split; a workstream above 2,500 such lines is split into lettered sub-workstreams before review (WS-28's feature commit: 1,152). Review fixes are new commits, never amends. Check: S10.

**A12. Honest reporting.** Hand-back, record and `FU` list what is not done, not run and still open, as prominently as what is done. A result contradicting an earlier claim is reported as a correction with evidence. A failed or unavailable tool is stated with its substitute; never paper over a missing channel.

**A13. Safety rails.**
1. Never point a branch binary at `/Users/for_work/.xmustard-eval/data` (schema 4 / CSR 2 break v0.1.1); branch binaries use `/Users/for_work/.xm-parity-scratch/data` and scratch ports; never replace anything under `~/.xmustard-eval/bin`.
2. No box identifier anywhere committed or quoted (§4 rule 2). S11 reads `LP` and prints counts only; run it on `git diff --cached` before every commit as well.
3. Never edit the integration tree outside §3 step 6, and never while the lock exists (unless you hold it).
4. Real client configs and repositories: §4 rule 5.

**A14. Word and idiom greps** (S14): banned prose words in added `.md` lines; `\.unwrap\(\)` in added non-test `.rs` lines; `context\.Background\(\)` in added non-test `.go` lines under `cmd/xmustard-api`, `internal/mcpserver`, `internal/workspaceops`; emoji or `!` at sentence end in added prose. Each hit removed or explained.

#### A-S. Slop self-audit (author runs after `xm-review-run.sh` created `$R`, before triage)

Run with `bash` from `$WT` after exporting `WSU` (e.g. `WS-43`) and `R`. Writes S1..S11 and S14 to `$R/slop-audit.md`; then append S5's mutation rows, S12 and S13 by hand, plus one disposition line per section ("none", or each hit and what was done). The Mac's zsh login shell does not split unquoted variables: use `bash`.

```bash
# Run with bash from $WT. Needs: WSU (e.g. WS-43) and R (the round directory) set.
MB=$(git merge-base feat/parity-v2 HEAD)
LP=/Users/for_work/Developer/xMustard/.git/xm-parity/leak-patterns.txt
CODE=(-- '*.go' '*.rs' '*.ts')
NONTEST=(-- . ':(exclude,glob)**/testdata/**' ':(exclude,glob)**/*_test.go' ':(exclude,glob)**/tests/**' ':(exclude,glob)**/test/**' ':(exclude)docs')
added() { git diff -U0 "$MB"..HEAD "$@" | rg '^\+' | rg -v '^\+\+\+'; }
section() { printf '\n## %s\n$ %s\n' "$1" "$2"; }
{
  printf '# slop audit %s at %s (merge base %s)\n' "$WSU" "$(git rev-parse --short HEAD)" "$(git rev-parse --short "$MB")"

  section S1 'stub and TODO markers in added lines'
  added | rg -n '\b(TODO|FIXME|XXX|HACK)\b|unimplemented!|todo!\(|not implemented|panic\("unimplemented|placeholder (value|impl|implementation)|stub(bed)? (out|for now)'
  echo "rg_exit=$? (1 = none)"

  section S2 'narrating comments'
  added "${CODE[@]}" | rg -i '^\+\s*(//|#)\s*(now\b|first,|then\b|next,|step \d|this (function|method|test)\b|here we\b|we (now|then)\b|added\b|changed\b|updated\b|removed\b|fixed\b|new:|as requested|per (the )?review)'
  echo "rg_exit=$? (1 = none)"

  section S3 'comment density (added comment lines / added non-blank lines)'
  echo "$(added "${CODE[@]}" | rg -c '^\+\s*(//|/\*|\* )') / $(added "${CODE[@]}" | rg -cv '^\+\s*$')"

  section S4 'formatting: gofmt on changed Go files, cargo fmt flagged files'
  git diff --name-only --diff-filter=AM -z "$MB"..HEAD -- '*.go' | xargs -0 gofmt -l
  echo "gofmt_listed_above (none = clean)"
  (cd rust-core && cargo fmt --check -- -l 2>/dev/null) | sort -u
  echo "changed .rs files:"; git diff --name-only --diff-filter=AM "$MB"..HEAD -- '*.rs'

  section S5 'new tests (each needs a mutation row below)'
  git diff -U0 "$MB"..HEAD -- '*_test.go' | rg -o '^\+func (Test\w+)' -r '$1'
  git diff -U0 "$MB"..HEAD -- '*.rs' | rg -A2 '^\+\s*#\[test\]' | rg -o 'fn (\w+)' -r '$1'
  git diff -U0 "$MB"..HEAD -- 'integrations/**/*.ts' | rg -o "^\+\s*(test|it)\(['\"]([^'\"]+)" -r '$2'

  section S6 'new Go functions whose name is defined more than once'
  added -- '*.go' | rg -o '^\+func (\([^)]*\) )?([A-Za-z0-9_]+)' -r '$2' | sort -u | while read -r n; do
    c=$(rg -c --no-filename "^func (\([^)]*\) )?$n\(" api-go | paste -sd+ - | bc)
    [ "${c:-0}" -gt 1 ] && echo "DUP? $n x$c"
  done
  echo "done"

  section S7 'new flags and environment variables'
  added -- '*.go' | rg -o 'fs\.(?:String|Bool|Int|Int64|Uint|Duration)\("([a-z0-9-]+)"|fs\.Var\([^,]+,\s*"([a-z0-9-]+)"' -r '$1$2' | sort -u
  added | rg -o 'XMUSTARD_[A-Z0-9_]+' | sort -u | while read -r v; do
    printf '%s existing_at_base=%s readers=%s\n' "$v" "$(git grep -q "$v" "$MB" -- api-go rust-core integrations && echo yes || echo no)" \
      "$(rg -l --glob '!*_test.go' "$v" api-go rust-core integrations 2>/dev/null | paste -sd, -)"
  done

  section S8 'added doc lines (map each behaviour claim to a test in the record)'
  added -- '*.md' ':(exclude)docs/plans'

  section S9 'changed files not named in the plan row'
  awk -v h="### $WSU " 'index($0,h)==1{p=1;print;next} p&&/^### /{exit} p' docs/plans/2026-09-25-parity-build-plan.md \
    | rg -o '`([^`]+)`' -r '$1' | sort -u > "$R/.planned.txt"
  git diff --name-only "$MB"..HEAD | grep -vxFf "$R/.planned.txt"
  rm -f "$R/.planned.txt"

  section S10 'per-commit size, non-test non-fixture non-doc'
  git log --no-merges --format='%h %s' --shortstat "$MB"..HEAD "${NONTEST[@]}"

  section S11 'leak patterns in added lines (counts only; the strings are never printed)'
  added | rg -n 'BEGIN (RSA|OPENSSH|EC) PRIVATE|xox[bp]-|ghp_[A-Za-z0-9]{20}|sk-[A-Za-z0-9]{20}'
  echo "rg_exit=$? (1 = none)"
  [ -s "$LP" ] || echo "box_leak_check=NOT RUN (pattern file missing: ask the owner)"
  git diff "$MB"..HEAD | rg -c -F -f "$LP"
  echo "box_leak_rg_exit=$? (1 = none)"

  section S14 'banned words, unwrap, context.Background, emoji'
  added -- '*.md' | rg -n -i '\b(enhanced|robust|comprehensive|seamless|leverage|utilize|ensure)\b|[\x{1F300}-\x{1FAFF}]|![ ]*$'
  echo "words_rg_exit=$? (1 = none)"
  git diff -U0 "$MB"..HEAD -- 'rust-core/src/**' ':(exclude,glob)**/tests/**' | rg -n '^\+.*\.unwrap\(\)' | rg -v '#\[cfg\(test\)\]|mod tests'
  echo "unwrap_rg_exit=$? (1 = none)"
  git diff -U0 "$MB"..HEAD -- 'api-go/cmd/xmustard-api/*.go' 'api-go/internal/mcpserver/*.go' 'api-go/internal/workspaceops/*.go' ':(exclude,glob)**/*_test.go' | rg -n '^\+.*context\.Background\(\)'
  echo "background_rg_exit=$? (1 = none)"
} > "$R/slop-audit.md" 2>&1
echo "wrote $R/slop-audit.md"
```

What passes: **S1**, **S2**, **S11**, **S14**: `rg_exit=1` (S1 hits may instead name a `WS-NN` owner and a `FU` line, making the deliverable partial; S14 `unwrap`/`Background` hits need a one-line reason in the record). **S3**: both numbers recorded; above 25% the reviewer reads every comment (WS-28: 232/1747, 13%). **S4**: gofmt lists nothing; `cargo fmt` lists only `index/watch.rs`, `run_wrapper.rs`, `syntaxcheck.rs` and none of the changed files. **S5**: one mutation row per test as a table line: `| <test> | <asserts> | <file:line change> | <focused command> | <its FAIL line> | <git status after restore> |` (the gate requires a line naming each test that contains `FAIL`). **S6**: each `DUP?` explained or merged; B6.4's `search` result in `dogfood.md`. **S7**: every new name has a non-test reader, a test and a doc. **S8**: every behaviour sentence maps to a test or command. **S9**: each unplanned path has a reason (tests, fixtures, plan need none). **S10**: commits above 800 insertions carry a split rationale. **S12** (by hand): every changed function with four or more branches on one subject, marked "table", "match", "guard clauses (security)" or "left: reason". **S13** (by hand): evidence index: each number or pass claim in the record with the log path, the raw logged string and the `rg -F` line that finds it. The block was run on the WS-28 range (`0a0b253..24f6d84`) while this appendix was written (S1, S2, S11 nothing; S3 232/1747; S4 the known Rust files; S5 12 Go tests; S6 `DUP? exitCode x2`, `DUP? text x5`, methods on different types; S9 24 paths because WS-28's section names few files; S10 1,152 insertions on the feature commit); S14 was added afterwards and is untested on a real range.

#### A-R. Reviewer rejection criteria (any one returns the row to its author)

1. `slop-audit.md` missing a section, or a pasted output that does not match a rerun at `HD`.
2. A number or pass claim with no log, or a spot-check miss.
3. A pipe-truncated test run cited as evidence, or a cited test that was skipped.
4. A stub, placeholder or `TODO` inside a deliverable called done.
5. A new test that survives its mutation, has no mutation row, or computes its expected value with the code under test.
6. A golden changed with no sentence explaining the intended change.
7. A duplicate helper, single-implementation interface, dead flag or undocumented env variable.
8. A doc sentence describing behaviour the diff lacks, or planned behaviour written as shipped.
9. A changed file outside the row with no reason, or a mixed refactor-and-behaviour commit.
10. A channel missing from `R` without an `unavailable` line, or a changed file no channel covered.
11. A blocker or major closed as `rejected` without the reviewer's own `second_reviewer` entry.
12. A branch binary run against `~/.xmustard-eval/data`, a real client config touched, or a box identifier in anything committed.

### Part B. Mandatory review tooling

Every workstream diff goes through: four review channels (OpenCodeReview, Codex built-in review, Codex spec review, OpenCode review), xMustard's finding anchoring, a reviewer-written triage ledger, and the gate. Round 1 runs after the author's full box gate passes on the commit to be reviewed. Each fix round is a new round directory.

**B1. One-time setup (owner, before hand-off; README-owner).** `mkdir -p .git/xm-parity/bin .git/xm-parity/reviews /Users/for_work/.xm-parity-scratch/data`; copy the tested `xm-review-run.sh`, `xm-review-gate.py`, `findings.schema.json` (B9 lists them byte-identical) into `.git/xm-parity/bin/`, `chmod +x` the two scripts; create `LP`; install the pre-commit hook; start the scratch API (B6). Per worktree, the executor builds the review-tagged ops binary (a 6-second `go build` on the Mac, not a suite): `cd "$WT/api-go" && go build -tags review -o /Users/for_work/.xm-parity-scratch/xmustard-ops-review-ws-<id> ./cmd/xmustard-ops`. The review subcommands exist only under `-tags review` (`api-go/cmd/xmustard-ops/review_*.go`); `review anchor`, `review record`, `review gate` ran on a scratch data dir against the WS-28 worktree.

**B2. The review round: one command (the reviewer runs it).**

```bash
export XM_AUTHOR=gpt-6-luna                 # the model that wrote the change
export XM_CODEX_REVIEW_MODEL=gpt-6-sol       # a Codex model other than the author
export XM_OPS_REVIEW=/Users/for_work/.xm-parity-scratch/xmustard-ops-review-ws-<id>
/Users/for_work/Developer/xMustard/.git/xm-parity/bin/xm-review-run.sh WS-<ID> "$WT" <N>
echo "reviewer=<your model id>" > "$R/reviewer.txt"; echo "at=$(date -u +%FT%TZ)" >> "$R/reviewer.txt"
```

| Author | `XM_CODEX_REVIEW_MODEL` | OpenCode channel `XM_OPENCODE_REVIEW_MODEL` |
|---|---|---|
| `gpt-6-luna` | `gpt-6-sol` (verified in Codex) | default `zai-coding-plan/glm-5.3` (verified; a non-OpenAI family by design; §5 item 13) |
| `gpt-6.1-sol` | `gpt-6-luna` (verified) | same |

`gpt-6-astra` is for the one bounded decision call after a second failed round (B5). The script refuses a dirty worktree, an existing round directory, a missing `XM_AUTHOR`, a reviewer model equal to the author, and an empty plan section. It writes in `$R`:

| File | Producer | Content |
|---|---|---|
| `range.txt`, `exit-codes.txt` | script | `MB`, `HD`, models, times, one `channel=exit` line per step, and `sha256 <file>=<hex>` seals for every channel output |
| `diff.patch`, `background.md` | `git diff MB HD`; the first `### WS-<ID> ` section | the reviewed change and its spec |
| `ocr-preview.json`, `ocr-rules.md` | `ocr delegate preview/rule --repo $WT --from $MB --to $HD` | reviewable files (mode, refs) and OCR's per-language rules |
| `ocr-review.json` or `ocr_review=unavailable` | `ocr review ... --audience agent --format json --effort high --background-file background.md`, only if `ocr llm test` exits 0 | OCR's LLM review (provider `codex-luna`, B11); the hand-performed B3 path is the fallback only when `ocr llm test` fails |
| `codex-review.md`, `codex-review.log` | `codex exec review --base feat/parity-v2 -m $XM_CODEX_REVIEW_MODEL -c 'sandbox_mode="read-only"' --ephemeral -o codex-review.md` in `$WT` | Codex's own review; findings tagged `[P0]`..`[P3]` |
| `codex-spec.findings.json` | `codex exec -C $WT -m $XM_CODEX_REVIEW_MODEL -s read-only --ephemeral --output-schema findings.schema.json -o ...` | findings in OCR's closed shape plus per-file coverage, against the plan row and Part A |
| `opencode.jsonl`, `opencode.findings.json` | `opencode2 run --agent plan -m $XM_OPENCODE_REVIEW_MODEL --format json --file diff.patch "<spec prompt + output contract>"` in `$WT`; the block between `BEGIN_FINDINGS`/`END_FINDINGS` is extracted | the same shape from a different model family |
| `*.anchor.json` | `xmustard-ops review anchor <ws> --base $MB --head $HD --findings <file> --data-dir <scratch>` | per finding: anchor status, `code_present`, `in_changed_hunk`, `support` |

Facts the script relies on (checked 2026-09-30): `codex exec review --base` cannot take custom instructions (`error: the argument '--base <BRANCH>' cannot be used with '[PROMPT]'`), hence the separate spec review; `codex exec` waits on stdin when open, so every call ends with `< /dev/null`; OCR's default rules exclude tests, `testdata` and Markdown from `ocr-preview.json` (WS-28: 23 reviewable, 6 excluded), so test and doc coverage comes from the Codex and OpenCode channels and the gate checks the union; `xmustard-ops review anchor` reads an object with `findings` plus other members, each finding carrying only the closed keys, at most 50 per input (`api-go/internal/review/findings.go`); a quote absent from the change comes back `unanchored`/`unsupported`. The whole pipeline ran end to end on a two-commit toy repository (`toy-review-r1/`): every channel exited 0 except `ocr_review=unavailable`; one toy round took about five minutes.

**B3. Fallback only: when `ocr llm test` fails (for example the proxy or tailnet is down).** The reviewer performs OCR's delegation contract by hand, as `research/open-code-review/skills/open-code-review-delegate/SKILL.md` steps 4-6 specify: a checklist of every `reviewable_files` entry; per file, read its diff, apply its rule group from `ocr-rules.md`, read the surrounding code, mark `reviewed` or `not_reviewed` with a reason; do not stop at the first high-severity issue. Write `$R/ocr-delegate.findings.json` as `{"findings": [...], "coverage": [...]}` in the schema shape, with `existing_code` verbatim, and **each `reviewed` coverage entry carrying a `quote`: one verbatim line from `diff.patch` of that file** (the gate rejects a `reviewed` entry whose quote is not in `diff.patch`). Anchor it: `WSID=$(jq -r .change.workspace_id "$R/codex-spec.findings.anchor.json"); XMUSTARD_DATA_DIR=/Users/for_work/.xm-parity-scratch/data "$XM_OPS_REVIEW" review anchor "$WSID" --base $MB --head $HD --findings $R/ocr-delegate.findings.json --data-dir /Users/for_work/.xm-parity-scratch/data > $R/ocr-delegate.findings.anchor.json`. LLM mode is configured (B11); do not edit `~/.opencodereview/config.json`. If `ocr llm test` fails, report the proxy as down rather than switching providers.

**B4. Triage: one ledger per round, written by the reviewer.** `$R/triage.json` is an array; each entry:

```json
{"id": "ws43-r1-01", "severity": "major", "problem": "path:line: what breaks, for which input", "fix": "the change that resolves it",
 "source_refs": ["codex-spec:3", "opencode:1", "codex-review:2"], "path": "api-go/...", "start_line": 120, "anchor": "supported",
 "status": "open", "fix_commit": null, "evidence": "", "second_reviewer": null}
```

`source_refs` names each channel finding by `<channel>:<index>` (1-based order in that channel's `findings` array; `codex-review:<n>` is the n-th `[Px]` line of `codex-review.md`; `ocr-delegate:<n>`, `ocr-review:<n>` likewise). **Every channel finding must appear in some entry's `source_refs`**; the gate fails otherwise. Rules: (1) deduplicate same-path overlapping findings into one entry listing every ref, higher severity wins; (2) severity map: `critical`, `[P0]`, any security or trust bypass, data loss, a broken budget line, a failing gate, fabricated evidence → **blocker**; `high`, `[P1]`, or `medium`/`[P2]` describing wrong behaviour, an unmet spec requirement or a Part A reject criterion → **major**; the rest → **minor**; the reviewer may raise with a reason, lower only with evidence; (3) unanchored findings are read, never dropped: re-anchor or reject with `evidence: "unanchored: quote not in <MB>..<HD>; checked <file>:<line>"`; (4) closing: `fixed` needs `fix_commit` (a commit **after** the reviewed `HD`, contained in the branch) and `evidence` naming the test or command that shows the behaviour (for a bug, the regression test that fails without the fix); `rejected` needs `evidence` citing code or a test, and for a blocker/major `second_reviewer` equal to `reviewer.txt`'s reviewer (never the author); `deferred` is minors only, with the id in `FU` under the Sunday section; (5) open blockers/majors carry into round N+1 by id; the final ledger is copied to `.git/xm-parity/findings/ws<id>-findings.json` (the canonical findings shape from now on; `ws35-findings.json` is the closest older example). Optional: `review record` into the scratch store (`--producer agent`); `review triage` needs a verifier token and was not run.

**B5. Gate: what must hold before the merge step.** On the exact commit that merges:

1. `python3 /Users/for_work/Developer/xMustard/.git/xm-parity/bin/xm-review-gate.py "$R" "$WT" "$MB" "$XM_AUTHOR" /Users/for_work/Developer/xMustard/.git/xm-parity/followups.md --leak-patterns "$LP"` prints `gate=PASS`. It fails on: a missing, empty or edited channel file (sha256 seal); an empty `background.md`; a reviewer equal to the author; a changed file of the reviewed range no channel covered; a delegate coverage entry without a verbatim quote; a channel finding no triage entry references; a blocker/major not closed as B4 requires; a `fix_commit` equal to or before the reviewed head; a minor neither fixed, rejected nor deferred to `FU`; a `slop-audit.md` missing S1..S13 or reporting a hit in S1/S2/S11; a stub, narrating comment or leak-pattern hit the gate itself finds on rerun; an S5 test without a mutation row; fewer than three `dogfood.md` rows. Verified on a toy repository with ten scenarios (evidence `gate-v2-test/`): a correct round passes; an empty ledger with channel findings, a `fix_commit` equal to `HD`, a tampered `codex-review.md`, reviewer equal to author, a quote-less delegate entry, a leak-pattern hit, a missing mutation row, an empty `background.md` and a `TODO` in the range each fail with the stated reason.
2. If round N had any blocker or major, round N+1 ran on the fix commits (a new `R`) and ended with none open.
3. The full box gate on `HD` (A1.3), log cited; then the merge recheck (§3 step 6) on the merge commit, written to `$R/merge-recheck.md`.
4. `slop-audit.md` complete (A-S), `dogfood.md` present (B6), `reviewer.txt` present.
5. The record's *review round N* bullet lists each triage id with its closure, names `R`, and pastes the `gate=` line.

Round limit: if round 2 ends with an open blocker or major, park the row: one bounded `codex exec -m gpt-6-astra -s read-only --ephemeral "<the finding, both positions, the options>" < /dev/null` may inform the `PARKED` record; the decision goes to the owner through `FU` and the hand-back. Minors never block once fixed, rejected or deferred.

**B6. Dogfooding: xMustard's MCP tools on this repository.** Two servers:

- **Read-only, `:8077`**: the owner's v0.1.1 install. Executors call only `ground`, `recall`, `search`, `explain`, `impact` there; never `remember` or `verify`. It lacks this week's branch behaviour (WS-28 memories on explain/impact, WS-36 paging, and later), so a missing feature there is not a bug in your branch.
- **Scratch, `:8078`**: a second v0.1.1 API the owner starts once (README-owner): `XMUSTARD_DATA_DIR=/Users/for_work/.xm-parity-scratch/data XMUSTARD_API_PORT=8078 XMUSTARD_AUTH=required XMUSTARD_AUTH_TOKENS="luna:agent:<t1>,sol:agent:<t2>" /Users/for_work/.xmustard-eval/bin/xmustard-api` (`id:role:token`; `agent` = proposer+verifier, `docs/SECURITY.md` "Tokens"). Two distinct identities keep the distinct-verifier rule meaningful. Each executor gets its own token from the owner and sets `XM_TOKEN`. `remember` and `verify` go here only.

Codex launches `xmustard-mcp` itself (`[mcp_servers.xmustard]` in `~/.codex/config.toml`, `:8077`). OpenCode has no `xmustard` entry, ignores `OPENCODE_CONFIG` (checked with `opencode2 debug config`), a project `opencode.json` in a worktree is not gitignored, and the owner's global config is off limits; the installed v0.1.1 `xmustard-ops mcp-config --client opencode` also prints the wrong form (JSON `mcpServers`; a build of `5e8cb3a` prints the right `mcp.servers.xmustard`). So in either harness the verified way is this helper, run from the worktree in `bash`:

```bash
xmcall() { local base=${XM_BASE:-http://127.0.0.1:8077}; printf "%s\n" \
  "{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\",\"capabilities\":{},\"clientInfo\":{\"name\":\"${XM_AGENT:-executor}\",\"version\":\"0\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}" \
  "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}" \
  | XMUSTARD_API_BASE=$base ${XM_TOKEN:+XMUSTARD_API_TOKEN=$XM_TOKEN} /Users/for_work/.xmustard-eval/bin/xmustard-mcp \
  | jq -c 'select(.id==1) | .result.content[0].text | fromjson? // .'; }
xmcall ground '{}' | jq -c '{workspace_id, head: .drift.current_head, has_baseline: .drift.has_baseline}'
XM_BASE=http://127.0.0.1:8078 XM_TOKEN=$XM_TOKEN xmcall remember '{"content":"...","paths":["..."]}'
```

Run from the WS-28 worktree against `:8077` it printed `{"workspace_id":"ws-28-153bd6c746","head":"24f6d84…","has_baseline":true}`. The `XM_TOKEN` form against `:8078` is untested (the scratch API did not exist while this was written); `api-go/internal/mcpserver/backend.go` reads `XMUSTARD_API_TOKEN`, so it should pass the bearer token; if it does not, use `curl -H "Authorization: Bearer $XM_TOKEN"` against `POST http://127.0.0.1:8078/mcp` with the same three frames and say so in `dogfood.md`.

Required calls, each a row in `$R/dogfood.md` (`| tool | arguments | bytes | what you used | wrong/stale/useless details |`):

1. **Session start in a worktree:** `ground`; check `workspace_id` is the worktree's and `drift.current_head` equals `git rev-parse HEAD`. Codex sends no MCP roots, so the server resolves the workspace from its working directory; if wrong, pass `workspace_id` explicitly (`curl -s http://127.0.0.1:8077/api/workspaces`). A fresh worktree's first `ground` answers `no index baseline exists`; call it again before trusting `search`/`impact`.
2. **Before editing a file:** `recall` with `q=<task words>` and `paths=<file>`; `explain` with `path=<file>`.
3. **Before changing a symbol's behaviour or signature:** `impact` with `symbol=<name>`; list distance-1 dependents in the record. Outside Go and TS/JS the edges are name matches: leads, not proof.
4. **Before adding a helper:** `search` with `q=<concept>` (A6).
5. **After a non-obvious gotcha or a decision another agent needs:** `remember` on `:8078`, one fact per call, no secrets, no box details. Never `verify` your own proposal; the other executor may `verify` only after reading the anchored file at current `HEAD`, logged in its own `dogfood.md`.
6. **Size discipline.** v0.1.1 answers are large (`search` 26,848 B for `q=EnsureRegistrationBaseline`; `explain` of one Go file 39,803 B; `impact symbol=ParseCodexCommand` 57,012 B). Ask narrow questions; use `limit`/`max_chars`.
7. **Dogfood findings are findings:** a wrong, stale, oversized or confusing answer gets a `dogfood:` line in `FU` with the exact call, relevant bytes and what was expected. These feed WS-50 and the Sunday docs pass.

Branch builds of xMustard run only with a scratch data dir and scratch port (A13.1).

**B7. Parity-verification loop.** Parity here means: for each host the 2026-09-28 comparison studied, our integration's behaviour is re-measured against the reference and the matrix verdict moves only on a run. **When:** after every merge touching `integrations/`, `api-go/internal/evidence/`, `api-go/internal/hooks/`, `api-go/internal/toolcompat/`, `api-go/cmd/xmustard-ops/mcp_config.go`, `api-go/internal/review/`, `api-go/internal/anchor/`, or any MCP tool schema; and once on the frozen tip Saturday before 22:00 IST. **Where:** `/Users/for_work/Developer/xMustard/.git/xm-parity/parity/<YYYY-MM-DD>-<integration sha>/<host>/`, raw outputs only, plus one `matrix.md` per run: the comparison's §2 rows with a dated "re-checked" column, and §2b C1..C12 and O1..O14 each `fixed (<sha>, <test>)`, `open (<WS-NN>)` or `won't fix (<reason, owner>)`. Run on `$WT` or a scratch export of the integration sha (`git -C <integration> archive <sha> <paths> | tar -x -C <scratch>`), never in the integration tree. `P` = the host's parity directory, `T` = the tree checked.

- **OpenCodeReview** (`ocr` 1.12.9, `research/open-code-review` at `486022d`): `ocr delegate preview --repo "$WT" --from "$MB" --to "$HD" -f json > "$P/ocr-preview.json"`, then `review anchor` over `codex-spec.findings.json` into `$P/xm-anchor.json`. Evidence: OCR's reviewable set vs `git diff --name-only` with exclusion reasons; anchor counts by status and support. When WS-68 lands: its packet's file set vs OCR's and packet bytes vs `git diff -U3` bytes (≤1.5×). Once LLM mode exists: `ocr review` over the same range and the count our anchoring marks `supported`.
- **OpenCode** (installed 2.0.1; OCR's V1/V2 plugin under `research/open-code-review/plugins/open-code-review/opencode/`): `S=<scratch>; git -C <integration> archive <sha> integrations/opencode api-go | tar -x -C "$S"; (cd "$S/api-go" && go build -o "$S/xmustard-ops" ./cmd/xmustard-ops); cd "$S/integrations/opencode" && SMOKE_DIR="$S" OPS_BIN="$S/xmustard-ops" OPENCODE_BIN=/opt/homebrew/bin/opencode2 node test/smoke/smoke.mjs > "$P/opencode-smoke.log" 2>&1`, plus `npm run check` on the box. Evidence: every smoke line `ok` (12 on `3e5f242`); fixture-manifest version equals the installed one; O1..O14 re-marked; install step count vs OCR's. WS-40b's Stage D (failed-call path) is unverified live until a run shows it.
- **Codex** (codex-cli 0.156.1; `research/codex` at `44fe510`): on the box with `XMUSTARD_CODEX_BIN` pointing at the box's codex (WS-40a installed it under `~/xm-tools`; read the path there) and `node` on `PATH`: `cd api-go && go test -count=1 -v -run 'TestCodexHooksEndToEnd|TestCodexFixturesMatchTheRecordedPayloads|TestCodexHookGoldenSession' ./cmd/xmustard-api/`; `go test -count=1 -v -run 'TestCodexRecordedShellShapesWithinTheSpillLimit' ./internal/evidence/`; `go test -count=1 -v -run 'TestCodexHooksTrustAgainstTheInstalledCodex' ./cmd/xmustard-ops/`. Evidence: a `--- PASS` per test (a `--- SKIP` fails); block-reason bytes under Codex's 10,000-byte spill limit; C1..C12 re-marked; whether a `.codex-plugin` package exists (WS-44).
- **Claude Code** (`claude` 2.1.284; OCR's commands-only plugin): `claude plugin validate --json "$T/integrations/claude-code"`, `--strict` (exits 1 today on `author: No author information provided`; OCR's plugin has the same warning), and OCR's plugin for comparison; on the box `go test -count=1 -v -run 'TestHookGoldenSession' ./cmd/xmustard-api/`.
- **Pi** (`integrations/pi` README pins 0.87.1; OCR has no Pi integration): on the box `cd integrations/pi && npm ci && npm run check`, then `scripts/e2e/pi-adapter.sh` (native Postgres, or `XM_E2E_ALLOW_NO_POSTGRES=1` with the reason). Evidence: unit and e2e pass counts from the full log (v0.1.1 notes record the e2e as partly passing pending the large-result fixture, H2/WS-44); per-phase RSS peaks. "Ahead" holds only while the e2e shows capture, masking and compaction through the production redactor.
- **Cursor**: nothing to run until WS-40c lands, then its fixture tests. "Par, both weak, unverified" stays until WS-40c's record has recorded payloads.

Every re-check ends with one `FU` line: `parity <date> <sha>: <host> verdict unchanged|moved (<from> -> <to>) because <evidence path>`.

**B8. "Done enough for Sunday" for review and parity** is folded into §7.1 items 6-8. Deferred to Sunday: §7.2 item 7 and item 8.

**B9. The three files** (byte-identical copies live in the session scratchpad `goal-out/` and, after the owner copies them, in `.git/xm-parity/bin/`).

`findings.schema.json`:

```json
{"type":"object","additionalProperties":false,"required":["findings","coverage"],
 "properties":{
  "findings":{"type":"array","items":{"type":"object","additionalProperties":false,
    "required":["path","content","existing_code","category","severity","start_line","end_line"],
    "properties":{"path":{"type":"string"},"content":{"type":"string"},"existing_code":{"type":"string"},
      "category":{"type":"string","enum":["bug","security","performance","maintainability","test","style","documentation","other"]},
      "severity":{"type":"string","enum":["critical","high","medium","low"]},
      "start_line":{"type":"integer"},"end_line":{"type":"integer"}}}},
  "coverage":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["path","status","reason"],
    "properties":{"path":{"type":"string"},"status":{"type":"string","enum":["reviewed","not_reviewed"]},"reason":{"type":"string"}}}}}}
```

`xm-review-run.sh` (v2: seals outputs, refuses an empty plan section):

```bash
#!/bin/bash
# usage: xm-review-run.sh <WS-ID> <worktree> <round> [base-ref]
# Runs every mandatory review channel on one committed workstream diff and saves the raw
# outputs under $XM_REVIEW_ROOT/<ws>/r<round>/, sealing each output's sha256 into range.txt.
# It never edits the worktree. v2 (2026-09-30): refuses an empty plan section; seals outputs.
set -uo pipefail
WS=${1:?WS id, e.g. WS-43}; WT=${2:?worktree}; N=${3:?round number}; BASE_REF=${4:-feat/parity-v2}
ROOT=${XM_REVIEW_ROOT:-/Users/for_work/Developer/xMustard/.git/xm-parity/reviews}
R="$ROOT/$(printf %s "$WS" | tr 'A-Z' 'a-z')/r$N"
OCR=${XM_OCR:-/Users/for_work/.local/bin/ocr}
CODEX=${XM_CODEX:-/opt/homebrew/bin/codex}
OPENCODE=${XM_OPENCODE:-/opt/homebrew/bin/opencode2}
AUTHOR=${XM_AUTHOR:?set XM_AUTHOR to the model id that wrote the change}
CODEX_MODEL=${XM_CODEX_REVIEW_MODEL:?set XM_CODEX_REVIEW_MODEL to a Codex model other than the author}
OC_MODEL=${XM_OPENCODE_REVIEW_MODEL:-zai-coding-plan/glm-5.3}
[ "$CODEX_MODEL" != "$AUTHOR" ] || { echo "refused: the author may not review its own change ($AUTHOR)"; exit 2; }
OPS=${XM_OPS_REVIEW:-}                                   # xmustard-ops built with -tags review
DATA=${XM_SCRATCH_DATA:-/Users/for_work/.xm-parity-scratch/data}   # never ~/.xmustard-eval/data
PLAN=${XM_PLAN:-$WT/docs/plans/2026-09-25-parity-build-plan.md}
HERE=$(cd "$(dirname "$0")" && pwd)

[ -z "$(git -C "$WT" status --porcelain)" ] || { echo "refused: $WT has uncommitted changes"; exit 2; }
[ -e "$R" ] && { echo "refused: $R exists; use the next round number"; exit 2; }
mkdir -p "$R"
MB=$(git -C "$WT" merge-base "$BASE_REF" HEAD) || exit 2
HD=$(git -C "$WT" rev-parse HEAD)
printf 'ws=%s\nbase_ref=%s\nmerge_base=%s\nhead=%s\nauthor=%s\ncodex_model=%s\nopencode_model=%s\nstarted=%s\n' \
  "$WS" "$BASE_REF" "$MB" "$HD" "$AUTHOR" "$CODEX_MODEL" "$OC_MODEL" "$(date -u +%FT%TZ)" > "$R/range.txt"
git -C "$WT" diff "$MB" "$HD" > "$R/diff.patch"
awk -v h="### $WS " 'index($0,h)==1{p=1;print;next} p&&/^### /{exit} p' "$PLAN" > "$R/background.md"
[ "$(wc -c < "$R/background.md")" -gt 40 ] || { echo "refused: the plan has no '### $WS ' section; add the spec-only commit first (goal §3 step 1)"; rm -rf "$R"; exit 2; }
cp "$HERE/findings.schema.json" "$R/findings.schema.json"
rc() { echo "$1=$2" >> "$R/exit-codes.txt"; }

# 1. OpenCodeReview: file list, rules, and the LLM review when a provider is configured.
"$OCR" delegate preview --repo "$WT" --from "$MB" --to "$HD" -f json > "$R/ocr-preview.json" 2> "$R/ocr-preview.err"; rc ocr_preview $?
jq -r '.reviewable_files[].path' "$R/ocr-preview.json" | xargs "$OCR" delegate rule --repo "$WT" --from "$MB" --to "$HD" > "$R/ocr-rules.md" 2> "$R/ocr-rules.err"; rc ocr_rules $?
if "$OCR" llm test > "$R/ocr-llm-test.txt" 2>&1; then
  "$OCR" review --repo "$WT" --from "$MB" --to "$HD" --audience agent --format json --effort high \
    --background-file "$R/background.md" --output "$R/ocr-review.json" > "$R/ocr-review.log" 2>&1; rc ocr_review $?
else
  rc ocr_review unavailable   # the reviewer then writes ocr-delegate.findings.json by hand (appendix B3)
fi

PROMPT="Independent adversarial review of workstream $WS of xMustard. The change is git diff $MB..$HD in this repository (base $BASE_REF). \
Spec: the section '### $WS' of docs/plans/2026-09-25-parity-build-plan.md and its PAR rows in docs/research/PARITY_REQUIREMENTS_2026-09-25.md. \
Read the code; do not edit, build or commit. Report only defects you can point to in the new code: correctness, security and trust, memory and output budgets, \
spec conformance, tests that assert nothing or restate the implementation, stubs or TODOs counted as done, dead flags or config, duplicate helpers, \
docs that claim behaviour the code does not have, and if/else ladders a table, match or interface should replace (style, low). \
Quote the offending new-file lines verbatim in existing_code. Put every changed file in coverage, reviewed or not_reviewed with a reason."

# 2. Codex built-in review (its own prompt; --base cannot take custom instructions).
(cd "$WT" && "$CODEX" exec review --base "$BASE_REF" -m "$CODEX_MODEL" -c 'sandbox_mode="read-only"' --ephemeral \
  -o "$R/codex-review.md" < /dev/null > "$R/codex-review.log" 2>&1); rc codex_review $?

# 3. Codex spec review with a findings schema (OCR's closed finding shape plus coverage).
"$CODEX" exec -C "$WT" -m "$CODEX_MODEL" -s read-only --ephemeral --output-schema "$R/findings.schema.json" \
  -o "$R/codex-spec.findings.json" "$PROMPT" < /dev/null > "$R/codex-spec.log" 2>&1; rc codex_spec $?

# 4. OpenCode review on a non-OpenAI model, read-only plan agent, diff attached.
(cd "$WT" && "$OPENCODE" run --agent plan -m "$OC_MODEL" --format json --file "$R/diff.patch" \
  "$PROMPT Output, as your final message, exactly one JSON object between the lines BEGIN_FINDINGS and END_FINDINGS with keys findings (items: path, content, existing_code, category, severity, start_line, end_line; category bug|security|performance|maintainability|test|style|documentation|other; severity critical|high|medium|low) and coverage (items: path, status reviewed|not_reviewed, reason)." \
  < /dev/null > "$R/opencode.jsonl" 2> "$R/opencode.err"); rc opencode_run $?
jq -rs '[.[]|select(.type=="text")|.part.text]|join("\n")' "$R/opencode.jsonl" | python3 -c '
import json, re, sys
blocks = re.findall(r"BEGIN_FINDINGS\s*(.*?)\s*END_FINDINGS", sys.stdin.read(), re.S)
if not blocks: sys.exit("no BEGIN_FINDINGS block in the OpenCode output")
body = re.sub(r"^```(?:json)?\s*|\s*```$", "", blocks[-1].strip())
json.dump(json.loads(body), open(sys.argv[1], "w"), indent=1)' "$R/opencode.findings.json"; rc opencode_extract $?

# 5. xMustard's own review anchoring: which quoted findings exist in the change (dogfood, evidence only).
if [ -n "$OPS" ]; then
  case "$DATA" in "$HOME/.xmustard-eval"*) echo "refused: $DATA is the owner's install"; exit 2;; esac
  mkdir -p "$DATA"
  WSID=$(XMUSTARD_DATA_DIR="$DATA" "$OPS" workspace load --root-path "$WT" 2> "$R/xm-load.err" | jq -r .workspace.workspace_id)
  for f in codex-spec.findings.json opencode.findings.json ocr-review.json; do
    [ -s "$R/$f" ] || continue
    XMUSTARD_DATA_DIR="$DATA" "$OPS" review anchor "$WSID" --base "$MB" --head "$HD" --findings "$R/$f" --data-dir "$DATA" \
      > "$R/${f%.json}.anchor.json" 2> "$R/${f%.json}.anchor.err"; rc "anchor_${f%.json}" $?
  done
else
  rc anchor skipped_no_XM_OPS_REVIEW
fi
for f in diff.patch background.md ocr-preview.json codex-review.md codex-spec.findings.json opencode.findings.json ocr-review.json; do
  [ -s "$R/$f" ] && echo "sha256 $f=$(shasum -a 256 "$R/$f" | cut -d" " -f1)" >> "$R/range.txt"
done
echo "finished=$(date -u +%FT%TZ)" >> "$R/range.txt"
cat "$R/exit-codes.txt"
echo "review dir: $R"
```

`xm-review-gate.py` (v2):

```python
#!/usr/bin/env python3
"""Merge gate for one workstream review round (v2, 2026-09-30).

usage: xm-review-gate.py <review-dir> <worktree> <base-sha> <author> [followups.md] [--leak-patterns FILE]

Exit 0 only when all of these hold:
  1. every channel file exists, is non-empty, and its sha256 equals the one xm-review-run.sh
     recorded in range.txt (channel outputs are not edited after the run);
  2. background.md (the plan section) is non-empty;
  3. reviewer.txt names a reviewer other than the author and other than range.txt's author=;
  4. every changed file of the reviewed range (merge_base..head from range.txt, not HEAD) is
     covered "reviewed" by at least one channel; a delegate (hand-written) coverage entry must
     carry a verbatim `quote` that occurs in diff.patch;
  5. every finding every channel produced (codex-spec, opencode, ocr-review, ocr-delegate, and
     each [P0]..[P3] line of codex-review.md) is referenced by a triage entry's source_refs;
  6. every triage entry is closed: fixed => fix_commit is a strict descendant of the reviewed
     head and contained in HEAD, with evidence; rejected => evidence, and for blocker/major a
     second_reviewer equal to reviewer.txt's reviewer; deferred => minor only, id in followups;
  7. slop-audit.md has the headings S1..S13; S1, S2 and S11 report rg_exit=1; the gate reruns
     S1 and S2 on the reviewed range and (with --leak-patterns) S11, and they must find nothing;
     every test listed under S5 has a mutation row (a line naming the test and containing FAIL);
  8. dogfood.md has at least three table rows.
"""
import hashlib, json, pathlib, re, subprocess, sys

SEALED = ["diff.patch", "background.md", "ocr-preview.json", "codex-review.md",
          "codex-spec.findings.json", "opencode.findings.json"]
OPTIONAL_SEALED = ["ocr-review.json"]
REQUIRED = SEALED + ["triage.json", "slop-audit.md", "dogfood.md", "reviewer.txt", "range.txt"]
COVERAGE = ["codex-spec.findings.json", "opencode.findings.json", "ocr-review.json", "ocr-delegate.findings.json"]
GATED = {"blocker", "major"}
S1 = r"\b(TODO|FIXME|XXX|HACK)\b|unimplemented!|todo!\(|not implemented|panic\(\"unimplemented|placeholder (value|impl|implementation)|stub(bed)? (out|for now)"
S2 = r"^\+\s*(//|#)\s*(now\b|first,|then\b|next,|step \d|this (function|method|test)\b|here we\b|we (now|then)\b|added\b|changed\b|updated\b|removed\b|fixed\b|new:|as requested|per (the )?review)"


def git(wt, *args):
    return subprocess.run(["git", "-C", wt, *args], capture_output=True, text=True)


def sha256(p):
    return hashlib.sha256(p.read_bytes()).hexdigest()


def kv(text):
    return dict(line.split("=", 1) for line in text.splitlines() if "=" in line)


def findings_of(r, name):
    p = r / name
    if not p.is_file():
        return []
    doc = json.loads(p.read_text())
    return doc.get("findings", []) if isinstance(doc, dict) else []


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    leak_file = None
    if "--leak-patterns" in sys.argv:
        leak_file = sys.argv[sys.argv.index("--leak-patterns") + 1]
        args = [a for a in args if a != leak_file]
    rdir, wt, base, author = args[:4]
    followups = pathlib.Path(args[4]).read_text() if len(args) > 4 else ""
    r = pathlib.Path(rdir)
    errors = []

    # 1. files, seals
    for name in REQUIRED:
        if not (r / name).is_file() or (r / name).stat().st_size == 0:
            errors.append(f"missing or empty {name}")
    if not ((r / "ocr-review.json").is_file() or (r / "ocr-delegate.findings.json").is_file()):
        errors.append("missing ocr-review.json or ocr-delegate.findings.json")
    rng = kv((r / "range.txt").read_text()) if (r / "range.txt").is_file() else {}
    for name in SEALED + [n for n in OPTIONAL_SEALED if (r / n).is_file()]:
        want = rng.get(f"sha256 {name}")
        if not want:
            errors.append(f"range.txt has no sha256 for {name} (run xm-review-run.sh v2)")
        elif (r / name).is_file() and sha256(r / name) != want:
            errors.append(f"{name} changed after the run (sha256 mismatch)")

    # 2. spec present
    if (r / "background.md").is_file() and len((r / "background.md").read_text().strip()) < 40:
        errors.append("background.md is empty: the plan has no section for this workstream; add the spec-only commit first")

    # 3. reviewer identity
    rev = kv((r / "reviewer.txt").read_text()).get("reviewer", "").strip() if (r / "reviewer.txt").is_file() else ""
    if not rev:
        errors.append("reviewer.txt has no reviewer= line")
    elif rev in (author, rng.get("author", "").strip()):
        errors.append(f"reviewer {rev!r} equals the author")

    # 4. coverage on the reviewed range
    mb, hd = rng.get("merge_base", base).strip(), rng.get("head", "").strip()
    if not hd:
        errors.append("range.txt has no head=")
    changed = set(git(wt, "diff", "--name-only", mb, hd or "HEAD").stdout.split())
    diff_text = (r / "diff.patch").read_text(errors="replace") if (r / "diff.patch").is_file() else ""
    covered = set()
    for name in COVERAGE:
        p = r / name
        if not p.is_file():
            continue
        doc = json.loads(p.read_text())
        for c in doc.get("coverage", []):
            if c.get("status") != "reviewed":
                continue
            if name == "ocr-delegate.findings.json":
                q = (c.get("quote") or "").strip()
                if not q or q not in diff_text:
                    errors.append(f"delegate coverage for {c.get('path')} has no verbatim quote from diff.patch")
                    continue
            covered.add(c["path"])
    errors += [f"not reviewed by any channel: {p}" for p in sorted(changed - covered)]

    # 5. every channel finding is triaged
    triage = json.loads((r / "triage.json").read_text()) if (r / "triage.json").is_file() else []
    refs = set()
    for f in triage:
        refs |= set(f.get("source_refs", []))
    expected = set()
    for name in COVERAGE:
        chan = name.split(".")[0]
        for i, _ in enumerate(findings_of(r, name), 1):
            expected.add(f"{chan}:{i}")
    if (r / "codex-review.md").is_file():
        n = len(re.findall(r"\[P[0-3]\]", (r / "codex-review.md").read_text(errors="replace")))
        expected |= {f"codex-review:{i}" for i in range(1, n + 1)}
    errors += [f"channel finding {ref} is not referenced by any triage entry (source_refs)" for ref in sorted(expected - refs)]

    # 6. closure
    for f in triage:
        fid, sev, status = f.get("id", "?"), f.get("severity"), f.get("status")
        ev = (f.get("evidence") or "").strip()
        fix = f.get("fix_commit") or ""

        def fixed_ok():
            if not (ev and fix and hd):
                return False
            same = git(wt, "rev-parse", fix).stdout.strip() == git(wt, "rev-parse", hd).stdout.strip()
            after_head = git(wt, "merge-base", "--is-ancestor", hd, fix).returncode == 0
            in_branch = git(wt, "merge-base", "--is-ancestor", fix, "HEAD").returncode == 0
            return after_head and in_branch and not same

        closes = {
            "fixed": (fixed_ok, "fixed needs evidence and a fix_commit that is a strict descendant of the reviewed head and contained in HEAD"),
            "rejected": (lambda: bool(ev) and (sev not in GATED or (f.get("second_reviewer") == rev and rev != author)),
                         "rejected needs evidence, and for a blocker/major second_reviewer must equal reviewer.txt's reviewer"),
            "deferred": (lambda: sev not in GATED and fid in followups,
                         "only minors may be deferred, and the id must appear in the followups file"),
        }
        ok, why = closes.get(status, (lambda: False, f"status {status!r} does not close a finding"))
        if sev not in GATED | {"minor"}:
            errors.append(f"{fid}: severity {sev!r} is not blocker, major or minor")
        elif not f.get("source_refs"):
            errors.append(f"{fid}: no source_refs (which channel finding is this?)")
        elif not ok():
            errors.append(f"{fid} ({sev}): {why}")

    # 7. slop audit
    audit = (r / "slop-audit.md").read_text(errors="replace") if (r / "slop-audit.md").is_file() else ""
    for i in range(1, 14):
        if not re.search(rf"^## S{i}\b", audit, re.M):
            errors.append(f"slop-audit.md lacks heading S{i}")
    for s in ("S1", "S2", "S11"):
        sec = re.search(rf"^## {s}\b.*?(?=^## S\d|\Z)", audit, re.M | re.S)
        if sec and "rg_exit=1" not in sec.group(0):
            errors.append(f"slop-audit.md {s} does not report rg_exit=1")
    added = [l for l in git(wt, "diff", "-U0", mb, hd or "HEAD").stdout.splitlines() if l.startswith("+") and not l.startswith("+++")]
    if any(re.search(S1, l) for l in added):
        errors.append("gate rerun of S1 found a stub/TODO marker in the reviewed range")
    code_added = [l for l in git(wt, "diff", "-U0", mb, hd or "HEAD", "--", "*.go", "*.rs", "*.ts").stdout.splitlines() if l.startswith("+") and not l.startswith("+++")]
    if any(re.search(S2, l, re.I) for l in code_added):
        errors.append("gate rerun of S2 found a narrating comment in the reviewed range")
    if leak_file:
        pats = [p for p in pathlib.Path(leak_file).read_text().splitlines() if p.strip()]
        hits = sum(1 for l in added for p in pats if p in l)
        if hits:
            errors.append(f"gate rerun of S11 found {hits} box-identifier hit(s) in the reviewed range")
    s5 = re.search(r"^## S5\b.*?(?=^## S\d|\Z)", audit, re.M | re.S)
    if s5:
        tests = [t for t in re.findall(r"^(?:Test\w+|[a-z_][a-z0-9_]+)$", s5.group(0), re.M) if t not in ("done",)]
        for t in tests:
            if not any(t in l and "FAIL" in l for l in audit.splitlines() if not l.startswith("$")):
                errors.append(f"new test {t} has no mutation row (a line naming it with its FAIL output)")

    # 8. dogfood
    if (r / "dogfood.md").is_file():
        rows = [l for l in (r / "dogfood.md").read_text().splitlines() if l.startswith("|") and not re.match(r"^\|\s*-", l)]
        if len(rows) < 4:  # header + 3
            errors.append("dogfood.md has fewer than three table rows")

    for e in errors:
        print("GATE FAIL:", e)
    print(f"gate={'PASS' if not errors else 'FAIL'} changed={len(changed)} covered={len(changed & covered)} "
          f"channel_findings={len(expected)} triaged={len(triage)} reviewer={rev or '-'}")
    sys.exit(1 if errors else 0)


if __name__ == "__main__":
    main()
```

**B10. Command verification record** (this Mac, 2026-09-30): `ocr` help pages read; `ocr delegate preview` and `delegate rule` run (WS-28 range and toy repo, exit 0); `ocr llm test` failed on the earlier `zen`/`opencode` providers and passes on `codex-luna` and `proxy-gpt-61-sol` (B11). `codex exec review --base ... -m gpt-6-luna` run on the toy repo; with a prompt refused; `codex exec ... --output-schema` run; `-m gpt-6-sol` answers; `-m gpt-6.1-sol` refused. `opencode2 run --agent plan -m zai-coding-plan/glm-5.3 --format json --file <patch>` run; `opencode2 run -m openai/gpt-6.1-sol` answers; `opencode2 debug agents` lists `plan` as read-only; `opencode2 mcp list` has no `xmustard`. `xmustard-ops` `-tags review`: `workspace load`, `review anchor`, `review record`, `review gate` run on a scratch data dir. xMustard MCP v0.1.1 on `:8077`: `tools/list`, `ground`, `recall`, `search`, `explain`, `impact` run; `xmcall` run from the WS-28 worktree. `claude plugin validate [--json|--strict]` run on ours and OCR's. OpenCode plugin smoke: 12 `ok` on `3e5f242`. S1..S11 run on the WS-28 range. `xm-review-run.sh` v1: one full toy run and four refusal paths; v2's added refusal (empty section) and seal lines are syntax-checked (`bash -n`) but not re-run end to end. `xm-review-gate.py` v2: ten scenarios (B5.1).

Not verified: `ocr review` at `--effort high` on a large range; `opencode2 run "/review"`; any `gpt-6-astra` call; `xmustard-ops review triage`; `remember`/`verify` through MCP (not called, to keep probes out of the owner's store); how Codex sets `xmustard-mcp`'s working directory (B6.1 covers it); any box command in B7, the box's codex path, the Pi e2e; other OpenCode review models and whether a large diff fits their context; whether either executor's sandbox may write under `.git/xm-parity/` (§0.1 step 3 tests it; a refusal is a stop, not a relocation); the `XM_TOKEN` path of `xmcall`; S14 on a real range.


**B11. Model proxy (added 2026-09-30).** The owner's CLIProxyAPI on the `just-mini` machine is exposed to the tailnet only at `https://just-mini.<box>:8317/v1` (`tailscale serve --https=8317`; undo with `tailscale serve --https=8317 off` on that machine). It needs the proxy's own client key, which lives in `~/.config/xm-proxy/just-mini.key` (mode 600) on the owner's Mac; never write the key into a repo file or a log. Models that answer through it: `gpt-6-luna`, `gpt-6-sol`, `gpt-6.1-sol`, `gpt-6-astra` and others; the Claude models on that route are currently refused (`auth_unavailable`), and nothing in this goal needs them. `~/.opencodereview/config.json` carries the providers `codex-luna` (default), `proxy-gpt-sol`, `proxy-gpt-61-sol`, each with `api_key_cmd` reading that key file. OpenCode (`opencode2 run --standalone -m just-mini-proxy/gpt-6.1-sol`; the background service needs a restart to see the provider) and Codex CLI (`XM_PROXY_KEY=$(cat ~/.config/xm-proxy/just-mini.key) codex exec -c model_provider=just-mini -m gpt-6.1-sol -c model_reasoning_effort=low ... </dev/null`) are wired to the proxy and both answered on 2026-09-30. Codex's default effort on this Mac is `max` (a one-word reply used about 146k tokens), so always pass an explicit effort, and redirect stdin from `/dev/null` or it waits for input. Claude models stay off this route.