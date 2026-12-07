# xMustard agent harness — design for owner review (2026-12-07)

Status: draft for owner review. Nothing here is built; building starts after the owner answers the open questions in section 12.

Paths are relative to the repository root. `omp` means the oh-my-pi checkout at `research/oh-my-pi` (19.4.7). Claims about existing code were checked against files opened on 2026-12-07 and cite a file; claims about omp, opencode, t3code, grok-cli and codex come from the five research studies unless a file is cited. Nothing was run for this document, so no memory, latency or cost number below is a measurement.

## 1. Summary

**What the owner asked for, and where this design answers it**

| Request (2026-12-07) | Section |
|---|---|
| Own coding API, OpenAI-compatible only | 2, 4.4, milestone 3 (conformance probe) |
| One large orchestrator (Kimi, GLM-5.4 or MiniMax M4) delegating to sister models (MiniMax M3.1, GLM-5.3 Flash, DeepSeek V4.1 Flash) | 4.1, 4.2, HQ-9 |
| Optional long-context model for context management | 4.5 (`context` role, off unless declared) |
| Cheaper through efficient requests and tokens, not throttling | 4.3, 4.6, 5.1, 5.4, 5.5 |
| Lightest engine, no memory leaks, stable base | 3.2, 10.2 (soak slope gate), HQ-1 |
| State-of-the-art memory that supports all streaming | 4.4, 5, 5.8 |
| Base oh-my-pi, design like grok-cli, compatible with opencode v2 | 3, 6, 7.1 |
| Learn from t3code's Gemini integration and context swap | 5.3 (handoffs follow t3code's `ContextHandoff*`), HQ-2 (Gemini) |
| Agentic training data without any user data, on a secure system | 8, 9 |
| Three harness shapes: own CLI, a harness driving existing CLIs, an eval harness | 6, 7.3, 5.8 and 8.2 |


The product is a coding-agent harness plus a memory system, sold together.

- **Base:** oh-my-pi (omp) is the agent runtime. xMustard stays a local service (Go API on `127.0.0.1:8042` plus the Rust core) that omp reaches through an extension and that every other agent reaches through MCP. No fork of omp.
- **Models:** one OpenAI-compatible endpoint only. A large orchestrator model delegates by role to lighter sister models. An optional long-window model can act as a context librarian. Model and provider behaviour is configuration, never code.
- **Efficiency:** fewer and smaller requests by structure (stable cache prefix, whole-item handoffs with recovery pointers, zero-model-call compaction where possible, no polling). Throttling is not the method.
- **Streaming:** every surface streams, and every stream has a bounded buffer, a cut-stream outcome and cancellation that closes the upstream request.
- **Memory:** xMustard's propose, verify, promote, recall, recheck lifecycle is kept. This design adds a session-pinned projection that does not move when another agent writes, a typed handoff record for every model move, and per-request usage accounting.
- **UX:** grok-cli's habits (one event stream, three modes on Tab, one key vocabulary, a side question that never enters the transcript) are applied on top of omp's built-in modes, not beside them.
- **Ecosystem:** opencode v2 users get xMustard as an OpenAI-compatible provider, an MCP server and a plugin. Codex, Claude Code, OpenCode, Pi and Gemini are covered as worker CLIs or as model families, each with a stated limit.
- **Agentic data:** graded trajectories come only from first-party runs (evals, the owner's granted repositories, synthetic tasks). User sessions are never a source, and the rule is enforced by code: the capture sink does not exist unless a grant exists.

The one deliberate cost is a Bun runtime in the process tree. The xMustard-owned tree keeps its 50 to 100 MB line; omp is measured and reported as its own line.

## 2. Constraints and non-goals

**Constraints carried from the repository and the owner's request**

- OpenAI-compatible chat completions streaming is the only model wire format (`docs/VISION.md`, owner request).
- Local, no Docker, and roughly 50 to 100 MB for the xMustard-owned process tree (`AGENTS.md`). The gate is summed PSS of 100,000,000 bytes (`scripts/bench/rss_bench_v2.py`).
- The human is the final merge authority. Agents never merge or push (`api-go/internal/workspaceops/merge_approval.go`). Plan approve/reject and run accept stay role-only (owner decision, 2026-12-06).
- No data from users. Training data comes only from first-party runs unless a user explicitly opts in.
- Model and provider policy lives in data, not in Go or TypeScript string matching (omp `AGENTS.md`, "Model/Provider Policy Lives in KDL").
- Validation refuses rather than clamps.
- SQLite features in the governance store are whatever the bundled `modernc.org/sqlite` supports (`api-go/internal/govstore/store.go:53-55`); the store does not use the system `sqlite3`, so the macOS system version is not a constraint.

**Non-goals**

- Forking omp. Everything needed is on the extension API except two small host changes (section 3.4).
- A Gemini API client. t3code has none; its Gemini models arrive through the Antigravity CLI over ACP, a bring-your-own-subscription shape. Gemini reaches this harness only if the owner's endpoint serves it over OpenAI-compatible chat (open question HQ-2).
- Re-implementing the opencode server protocol in Go.
- A Responses API facade, unless Codex as a worker is required (section 7.3).
- Prompt-cache warming by default. omp's default is `idle` (`omp/packages/coding-agent/src/session/settings.ts:1404-1407`); the harness profile sets it to `off` because it spends requests on purpose.
- Snapcompact (history archived as images) as a default compaction method. It needs a vision reader and provider-specific frame geometry.
- A resident embedding or summarizer model in the process tree.
- Throttling as the efficiency method.
- Windows support until a Windows CI job exists.

## 3. Architecture and base

### 3.1 Decision

omp is the agent runtime, pinned by exact version and modified only by the patches in section 3.4. xMustard stays a service.

| Layer | Runtime | Owns | Processes |
|---|---|---|---|
| Agent loop | Bun/TypeScript, omp pinned | model requests, SSE, dialects, tool loop, session journal, compaction, subagent sessions, TUI, RPC and print modes | 1 per interactive session |
| Memory, grounding, governance | Go (`xmustard-api`) | nine MCP tools, verified memory, ground packets, evidence handles, budgets, injection policy, run records, usage ledger, grants | 1 resident |
| Index and graph | Rust (`xmustard-core`, `xmustard-relay`) | code index, search, impact, watcher, stdio relay | 1 worker, 1 relay per stdio client |

The boundary between Bun and Go is HTTP on loopback, never in-process. Reasons:

- omp's own figure for a subagent worker thread is about 100 to 300 MB (`omp/packages/coding-agent/src/thread/subagent-worker.ts`). The Bun runtime will be the largest process in the tree regardless, so Go state should not depend on a TUI process that users close and fork.
- The budget gate attributes memory by process role (`scripts/bench/rss_bench_v2.py`). Separate processes keep that gate meaningful.
- The same Go API already serves Claude Code, Codex, Cursor, opencode and Pi (`integrations/{claude-code,codex,cursor,opencode,pi}`).

Alternatives considered:

| Option | Why not the default |
|---|---|
| Fork omp | `coding-agent/src` alone is about 2,254 files. Every upstream fix would become a merge. The two patches in 3.4 cover the real gaps. |
| opencode v2 as base | A strong plugin API, but no in-band tool-call dialects for Kimi, GLM, MiniMax or DeepSeek, which omp has (`omp/packages/ai/src/dialect/factory.ts`). opencode stays an ecosystem target. |
| A pure Go harness inside xMustard | Would fit the 50 to 100 MB line, but means rebuilding streaming tool-call parsing, compaction methods, session trees and a TUI. Revisit only on the tripwire in HQ-1. |
| xMustard as MCP server only | Works today through `rust-core/src/bin/xmustard-relay.rs`. MCP alone cannot inject a ground packet into the first turn, replace context or gate a subagent spawn, so memory would be available but not state of the art. |

### 3.2 Process model and footprint

- Sisters, summarizers and the long-window model are remote HTTP streams plus run records. They are never child CLI processes or in-process runtimes, so more agents do not add processes.
- Harness runs set `task.workerThreads: 0` so subagents stay on omp's main thread. omp's defaults are 4 worker threads (`omp/packages/coding-agent/src/task/settings.ts:478-483`) and up to 32 concurrent subagents (`:444-448`); four workers at 100 to 300 MB each would swamp every other line. The harness also lowers `task.maxConcurrency` to 8.
- The xMustard-owned tree keeps its existing budget. omp is measured as its own line and given its own budget after measurement (section 10).
- Every streamed body, SSE line buffer and subscriber queue is admitted against a budget scope before it is allocated.

### 3.3 Components on the xMustard side

| Component | Path | Change |
|---|---|---|
| omp extension | `integrations/omp/` (new) | `package.json` pins `@oh-my-pi/pi-coding-agent`. Shared logic moves from `integrations/pi/src/` into `integrations/shared/` so Pi 0.87.1 and omp 19.4.7 are two thin hosts over one core. |
| Streaming chat client | `api-go/internal/modelrelay/` (new) | SSE `chat/completions` with tools, a bounded reader, usage from the final chunk, and a closed failure set. Reuses the dial guard and request builder in `api-go/internal/workspaceops/openai_providers.go`. |
| Usage ledger | `api-go/internal/govstore/usage.go`, `schema_v6_usage.sql` (new) | One row per model request, content-free. Registered in the migration slice in `api-go/internal/govstore/migrate.go`. |
| Role table | `api-go/internal/workspaceops/roles.go` (new), `data/roles.toml` | Binds each role to a provider, a model, a window, prices and limits. `modelLooksLike` in `provider_router.go:116` stops being on the delegation path. |
| Run lineage | `api-go/internal/workspaceops/run_control.go`, `workspace_reads.go` | `runRecord` gains `ParentRunID`, `Role`, `Budget`, `Outcome`, `FailureClass`. |
| Handoff store | `api-go/internal/govstore/handoffs.go` (new) | A handoffs table plus an append-only event log. It is separate from `session_events`, which is immutable and belongs to one session (`api-go/internal/govstore/schema.sql:351-353, 374-377`). |
| Readiness and reconciliation | `api-go/cmd/xmustard-api/reconcile.go` (new) | Runs after the store is ready and before MCP and run routes accept work. |
| Fake OpenAI server | `api-go/internal/openaifake/` (new) | Scripted SSE upstream for tests, bound to loopback port 0. |
| Dataset tool | `api-go/cmd/xmustard-dataset`, `api-go/internal/agentdata/` (new) | Section 8. |

### 3.4 The two omp patches

Both are small, documented and offered upstream. If either is accepted, the patch file is deleted.

1. **Memory backend registration.** omp's memory backends are a closed set (`MemoryBackendId = "off" | "local" | "hindsight" | "mnemopi" | "sharpshooter"`, `omp/packages/coding-agent/src/memory-backend/types.ts:17`; the settings enum at `memory-backend/settings.ts:16`) chosen by an if-chain (`memory-backend/resolve.ts`). The patch adds `xmustard` to the enum and adds `pi.registerMemoryBackend`. It is more than a few lines because `resolveMemoryBackend` is called from about eleven places. Choosing `xmustard` turns off `local`, `mnemopi`, `hindsight` and omp's own `memory` role extraction; the two memory systems are not combined. omp's `MemoryPromptPreparation` already provides staged recall with a `notice` and a `commit()` that delivers once (`memory-backend/types.ts:96-107`), so xMustard uses it instead of building a second delivery ledger.
2. **Project trust gate in the loader.** omp loads extensions, hooks and settings from `<cwd>/.omp` unconditionally (`omp/docs/hooks.md:80-81`, `omp/docs/extension-loading.md`), during `createAgentSession`, before any prompt could ask the user. Upstream Pi's trust gate was removed. The patch adds a check before project discovery so an untrusted directory contributes nothing. Until this patch exists, the README must say that opening an untrusted repository with omp runs code from that repository.

Patches live under `integrations/omp/patches/`. A test refuses an omp version bump until each patch still applies and the host contract test passes.

### 3.5 What the extension does

| omp event | xMustard action |
|---|---|
| `session_start` | Resolve tools for the caller and call `setActiveTools`, as `integrations/pi/src/index.ts` does. |
| `before_agent_start` | Fetch the ground packet and return it through `systemPrompt`, admitted on a pushed surface (section 9.2). |
| `context` | Append at most one developer message carrying recall, at a turn boundary only. |
| `tool_result` | Capture, project and mask, with an evidence handle for everything removed. |
| `context` (again, for masking) | Rewrite older tool results before the request. omp's `turn_end` handler returns nothing (`omp/packages/coding-agent/src/extensibility/extensions/types.ts:2110`), so the Pi extension's `turn_end` rewrite cannot be ported as it stands. |
| `session_before_compact` | Return the deterministic snapshot when its recovery promise holds; otherwise return nothing so omp's own method runs. |
| `before_subagent_spawn` | Allow only the designed agent definitions (`edit`, `locate`, `verify`, `review`) and enforce the depth cap. This event carries no task text (`types.ts:1338-1353`), so it cannot validate a brief. |
| `tool_call` | Refuse `git push`, `git merge`, force-push and branch-protection commands. |
| `after_provider_response`, `message_end` | Send one usage record per model request to the API. omp owns model calls, so omp is the usage source. |
| `session_shutdown` | Flush pending usage and ledger rows within a 2 s budget. |

The generated tool table covers ten tools: the nine MCP tools and `xmustard_expand`, which `integrations/pi/src/index.ts:94` registers separately.

## 4. Multi-model orchestration

### 4.1 Roles

The orchestrator names a role, never a model id. The spawn schema has no free model field.

| Role | Binding | Tools | Defaults |
|---|---|---|---|
| `orchestrator` | large model | read, task, remember | 400 steps |
| `edit` | flash sister | ground, search, explain, impact, apply | 120 steps, 200k tokens, 15 min |
| `locate` | flash sister, read-only | ground, search, explain, impact | 60 steps, 80k tokens, 8 min |
| `summarize` | flash sister | none | 1 call, 2k output |
| `verify` | orchestrator model, separate principal | read, test command | 40 steps |
| `review` | large or flash, per config | read | 60 steps |
| `context` | long-window model, optional | none | 1 call per compaction |
| `tiny` | lightest configured | none | title, side question |

omp resolves `@role` only for ids it knows: `default`, `smol`, `slow`, `tiny`, `memory`, `task`, `advisor`, `judge` and a few others (`omp/packages/coding-agent/src/config/model-roles.ts:57-90`). The harness therefore maps its roles onto omp's ids in `config.yml` (`modelRoles`), sets `compactionModel` per model entry for summaries, and keeps `data/roles.toml` for calls xMustard makes itself. Each role binds `accepts` kinds so a role cannot resolve to an unsuitable model.

### 4.2 Delegation protocol

- **Spawn:** omp's `task` tool with agent files under `.omp/agents/`. One call may carry several tasks.
- **Brief:** prose only, 400 words or fewer. No whole files or functions.
- **Write scope:** required for `edit` and empty for `locate`. Overlapping scopes among active `edit` siblings are refused.
- **Result envelope:** status (`completed`, `failed`, `blocked`, `cancelled`), a summary of 150 words or fewer, changed paths, evidence handles, usage and needs. The full output stays behind an `xm1.` handle.
- **Depth:** capped at 1.
- **In-flight children:** capped at 8.
- **Context:** a child starts fresh. xMustard assembles its first packet at spawn: the ground sections the brief names, top search hits, and promoted memory.
- **Delivery:** push only. The orchestrator does not poll, because each poll re-reads its whole prompt. omp has a `wait` tool; the orchestrator's instructions forbid it.

Where the brief is enforced: `before_subagent_spawn` sees the agent name, not the task. The extension therefore wraps the `task` tool through `ctx.invokeTool`, and the wrapper owns the brief schema and the write-scope check.

### 4.3 Scheduling, limits and retries

- **One retry owner.** omp retries model calls itself. The Go client retries once, only before the first byte, and otherwise reports the typed failure. Two retry engines would multiply upstream calls.
- **Buckets:** one per account (the API key or organisation) and one per model. Admission uses the smaller remaining allowance, because the sister models will likely share one account ceiling.
- **Unknown limits:** admit at once and count.
- **Retry-After:** captured once as an absolute deadline, in both delay-seconds and HTTP-date forms, and capped at 15 minutes.
- **Backoff:** 2 s doubling to a 10 s cap, with jitter.
- **Never retried:** `auth`, `invalid_request`, `payload_too_large`, a 402, a 413, `content_filter`.
- **Context overflow:** one compaction and one retry.
- **Limit recovery:** a run that ends on a usage limit with a future reset time is resumed exactly once by one timer. No polling.
- **Per-run budget:** each run carries a token cap and a request cap. Admission happens before each model call, and reaching the cap is a terminal outcome, not a 429.

### 4.4 Streaming contract

- omp's OpenAI adapter sends `stream: true` with `stream_options.include_usage`. Several compatible servers reject unknown fields, so `stream_options` is sent only after the conformance probe observes that the endpoint accepts it.
- `max_tokens` versus `max_completion_tokens` is a per-model `compat` entry in `models.yml`.
- A stream that ends without its finish chunk is a failed outcome, never a completed one, even when text was produced.
- A stream cut after text is marked partial, with a resume handle from the last complete tool call.
- An SSE line over 1 MiB becomes `payload_too_large`. The argument buffer is capped at 16 MiB.
- The Go `emit` callback returns an error, and the reader stops on the first one.
- omp's watchdog defaults are 900 s for first event and idle (`omp/packages/ai/src/utils/idle-iterator.ts:5-6`). The harness sets both to 120 s and records that a short idle timeout aborts long reasoning streams.
- Idle and first-event timeouts bracket only the HTTP stream, never a child's whole life.

### 4.5 The long-window context model

The `context` role exists only when a model with a window of 1M or more is declared at the endpoint. It is a librarian, not a carrier of history.

- It receives a capped, flattened text transcript plus the tools to page retained evidence.
- It returns a checkpoint and an index of handles.
- It never sits in the hot loop and never runs as a resident process.

### 4.6 Cost

- Every model request writes one usage row: uncached input, cached input, output, reasoning (a subset of output, never added twice), latency, first-event latency, role and model.
- Cost comes from the price table in `data/roles.toml`. `calculateCost` in `run_control.go:1404-1422` knows four OpenAI model ids and defaults everything else to a fixed price, so the owner's models would all be priced wrongly today. A model with no price is reported as `unpriced`, never as zero.
- A row whose usage was estimated rather than reported carries an `estimated` flag and is excluded from cost claims.

## 5. Memory and context system

### 5.1 Request layout

Each role sends one byte-stable system message, then history, then a changing tail.

```
[system]  role instructions, fixed for the run; one message with fixed section markers
[history] append-only; handoff items first
[tail]    memory recall, ground packet, the current brief
```

- One system message, because several OpenAI-compatible servers accept exactly one. The probe at provider registration records whether more are allowed.
- Nothing volatile goes before history: no clock, no revision counter, no recall results.
- Tool definitions keep a fixed order for the session (`api-go/internal/mcpserver/tools.go`).
- `tool_choice` is never forced. At the step cap, tools stay defined and only a final-answer instruction is appended.
- `prompt_cache_key` is the run id for the orchestrator, and parent run plus agent name plus ordinal for a child.

### 5.2 Session-pinned projection

Today the core projection puts the memory revision in its header and lists entries newest-first (`api-go/internal/workspaceops/memory_tiers.go:410-415`), and provider runs prepend up to 12 entries to each prompt (`runtime_settings.go:668-699`). In a multi-agent run, any agent's write changes that text for every agent.

The design pins it:

- Compile the projection once at session start and store it with the entry ids and revisions it holds.
- Drop the revision number from the header and order entries by id.
- On later turns, compare held ids with served revisions and emit one hidden note listing what changed.
- Give pins their own byte budget with eviction by session. The existing 64-entry compile cache (`memory_tiers.go:332-339`) does not bound per-session state.
- The pinned projection contains human-approved memory only, because it passes `SurfaceCore`. Facts a sister proposed and the orchestrator verified are peer-verified and reach other agents through the deferred index or `recall` (HQ-4).

### 5.3 Handoffs

A handoff is the unit that moves a thread between models. Every delegation and every model switch writes one.

- **Budget:** `min(64,000 bytes, 4 × token cap)` and `window − measured − current message − attachments − work reserve`. Attachments cost 8,192 tokens per image and 4,096 per other file. The reserve is at most half the window and 16,000 when occupancy is unmeasured.
- **Selection:** whole items, never byte-sliced. Priority is last user message, last assistant message, first user message, latest tool outcome, then conversation newest-first, then tool items.
- **Recovery:** omitted items are named by evidence handle. A handle may be absent because evidence expired or capture failed, and the coverage text then names the item as dropped.
- **Strategy:** `delta_since_last_seen` for a target that already saw the thread; `full_thread_summary` for a cold target; `checkpoint_only` for a short worker.
- **Delivery states:** `pending` before sending; `delivered` when the first stream event arrives; `rejected_before_consumption`, which is safe to resend; `uncertain` when acceptance cannot be shown, which requires a fresh context.
- **Retention:** handoff records have a count and byte cap per run and a retention class of their own.
- **Framing:** handoff text is history, not instructions. Reasoning content from one model is never replayed into another.

### 5.4 Compaction chain

Cheapest first. A result above 80% of the trigger is not committed and the next method runs.

1. **Shake.** Replace heavy tool results with recoverable handles. No model call.
2. **Snapshot.** The deterministic 2 KB snapshot from `integrations/pi/src/compaction.ts`, ported to Go.
3. **Reground.** For a worker: a fresh window from ground, promoted recall, the brief and the last exchange. No model call.
4. **Handoff summary.** The orchestrator's own model, on its warm prefix.
5. **Summarize.** A flash sister over a flattened text transcript with no tool definitions. Overflow drops the oldest exchange; two shrink steps, then fall back to the orchestrator's model.
6. **Context promotion.** Route to the `context` role.

This differs from omp's default order, `remote, snapcompact, handoff, shake, soft` (`omp/packages/coding-agent/src/session/compaction-methods.ts:45-51`), which spends a model call before the free methods. Snapcompact is enabled only when a vision role is configured.

A checkpoint is ephemeral. Its durable facts go to `remember` as candidates, and the orchestrator verifies them at the step where it already reads the child's result, so verification costs no extra request.

### 5.5 Cache-aware pruning

A tool result is blanked in place only when all hold:

- it is at least 50 tokens;
- the suffix after it is at most about 8k tokens, or the session has been idle past the cache lifetime;
- total savings are at least 20k tokens.

Supersede keys are deterministic because the nine tools know their own arguments: `search(query, index revision)`, `explain(path)`, `impact(arguments, HEAD)`. The original stays behind its handle.

### 5.6 Memory events

Memory is never pushed into a running stream. At each step boundary the harness reads the ledger after the last sequence it saw and delivers bounded notices: `memory.proposed`, `memory.verified`, `memory.invalidated`, `handoff.ready`, `child.completed`, `context.tokens`.

A notice names an entry id. Its text is fetched by `recall` and injection-scanned on delivery, so an unverified proposal never reaches another agent's context automatically.

### 5.7 Verification across agents

- Run-scoped memory works only when the harness's principals are listed in `trusted_run_key_principals`, which unset trusts nobody (`memory_scopes.go:243`).
- The author of an entry does not count as its verifier while the threshold is above 1 (`memory_verify.go:409-417`). At threshold 1 the author's own assertion can promote.
- The verifier must be a distinct owner, not only a distinct principal id (`memory_provenance.go`, `checkOwnerDistinct`).
- Open mode treats every caller as one identity, and `samePrincipal` returns false for it (`memory_scopes.go:198-204`). Multi-agent runs therefore require auth (HQ-3).

### 5.8 Measuring the context system

Four numbers, each with a committed baseline:

- **A. Tokens per solved task.** Uncached input, cached input, output, requests and compactions, split by role. Compared across the existing arms (`memory_off`, `ungoverned`, `governed_no_drift`, `governed_drift`) with a paired test. The claim is limited to a stated margin: the governed arm is not worse than `memory_off` by more than 10 points of solved rate at 95% confidence.
- **B. Recall quality.** A memory-recall gate beside `scripts/bench/retrieval_gate.py`: 200 memories, 40 paraphrased queries with gold ids, recall@5 and MRR. It is model-free and runs in CI.
- **C. Cache efficiency.** Cache hit rate from reported usage only, plus a warm-to-cold invalidation counter that names the property that changed. It is reported only when the endpoint returns usage.
- **D. Corpus.** A `context` task class with at least 20 tasks, including a planted wrong-but-plausible memory as a control.

These compare xMustard against its own ablations. A claim against a named competitor needs a separate, dated, first-party measurement (`AGENTS.md`).

## 6. CLI and UX

The owner likes grok-cli's design. What transfers is its consistency, implemented as an extension over omp's existing features.

- **One event stream.** omp's TUI, print, JSON and RPC modes already share `createAgentSession`. The extension adds a step-level JSON-lines emitter for headless runs with five kinds: `step_start`, `text`, `tool_use`, `step_finish` (with usage), `error`. Each line carries the session id.
- **Modes.** omp already has session modes and a conflict result when another mode blocks. The harness binds agent, plan and ask to Tab through `ctx.sessionModes` and gives each its tool set. Plan mode allows read-only tools only. Approvals go to xMustard's role-gated routes.
- **Side question.** omp already has a `/btw` turn. It runs on the `tiny` role and never enters the transcript.
- **Keys.** One vocabulary in every picker: Esc, arrows, Enter, type to filter. The slash menu scores exact, then prefix, then substring, and exposes one command per agent role.
- **Context meter.** Wired to omp's context-usage accessor, showing percent remaining from the last reported usage plus an estimated tail.
- **Theme.** Near-black background, grey text, colour only for mode, diffs and errors.
- **Title and recap.** On the `tiny` role with tight output caps. Recap is off by default.
- **Hooks.** omp discovers project hooks from `<cwd>/.omp/hooks`, so the trust patch (3.4) is what keeps a cloned repository from running a command. Hooks that xMustard itself defines live in user settings only.
- **Shell key table.** Each modal and the turn state machine is its own module.

Left out of grok-cli: per-turn MCP reconnects, a detached process per background job, API keys in plain settings, and the agent pushing branches.

## 7. Ecosystem compatibility

### 7.1 opencode v2

The checkout at `research/opencode` is version 2.4.5. "v2" is the architecture label, and its protocol is described as experimental in its own source. Four tiers, cheapest first:

| Tier | What xMustard provides | Cost |
|---|---|---|
| A. Provider | The owner's endpoint already speaks OpenAI chat completions with SSE, a `finish_reason` on every stream, and `usage` on request. | None beyond the documented contract |
| B. MCP server | `http://127.0.0.1:8042/mcp`, which exists. The nine tools must tolerate being called in sequence from a script. | None |
| C. Plugin | `integrations/opencode` gains a server entry that registers the tools, injects verified memory at the context hook, routes compaction and title requests to a light model through `experimental.model.resolve`, and supplies summaries at the compaction hook. | One milestone |
| D. Server protocol | Not planned. It would be about 35 hand-maintained groups against a generated client. | Out |

The plugin is pinned to the tested version; `integrations/opencode/package.json` currently pins `@opencode/plugin` 2.0.1. The harness also reads opencode's config roots (`opencode.json(c)`, `.opencode/agent`, `.claude`, `.agents`) so it can import agents and skills.

Experimental routes and hooks carry no compatibility guarantee, so the plugin treats them as optional and degrades when they are absent.

### 7.2 MCP

- MCP clients connect through `rust-core/src/bin/xmustard-relay.rs` or `/mcp`. The connection stays open for the session.
- Long `tools/call` responses send a comment heartbeat.
- The streamed handler has no write deadline. The API server sets `WriteTimeout: 300s` (`api-go/cmd/xmustard-api/main.go:133`), which would cut any stream at five minutes.
- `ground` answers 503 with `Retry-After` until the store is ready.

### 7.3 Worker CLIs

| Worker | Status | Limit |
|---|---|---|
| OpenCode v2 | Supported | Speaks OpenAI-compatible chat; pointed at the owner's endpoint through provider config. |
| Pi | Supported | Upstream Pi 0.87.1 with the existing `integrations/pi` extension. |
| Codex | Needs a Responses facade | `wire_api = "chat"` was removed; `"chat"` is rejected with "no longer supported" and `Responses` is the only variant (`research/codex/codex-rs/model-provider-info/src/lib.rs:113-147`). Codex works only if xMustard serves `/v1/responses` over loopback (HQ-5). |
| Claude Code | Bring-your-own endpoint | It speaks the Anthropic Messages API, not OpenAI-compatible chat. Off by default. |
| Gemini | A model family, not a worker | Served only if the owner's endpoint offers it over OpenAI-compatible chat. The Antigravity CLI is not adopted. |

Worker CLIs are opt-in, capped at one concurrent run, and excluded from the 50 to 100 MB line while they run; the docs say so.

## 8. Agentic data pipeline

### 8.1 Privacy boundary first

- **The sink does not exist without a grant.** In the daemon the capture sink is created only for a run the owner starts with explicit training intent, per run, and only for a repository with a grant in `sources.yml`. An unset store directory means no capture and no cost.
- **User sessions are never a source.** `POST /api/workspaces/{ws}/agent/query` and the hook routes have no path to the store.
- **No network.** The dataset packages import no `net` package, and a test checks the full dependency closure of the binary.
- **Nothing leaves the machine.** Export is a local write. Moving it to a trainer is the owner's manual step.
- **Outside the data directory.** The store refuses a directory inside `XMUSTARD_DATA_DIR`, so a store backup never contains training data.

### 8.2 Sources

| Class | Source | Grant |
|---|---|---|
| `eval_parity` | `xmustard-eval` over `eval/tasks/parity/corpus.yaml` | Corpus `license` on the allowlist, or a recorded owner decision |
| `synthetic` | Tasks the orchestrator drafts and `validate` accepts; includes the current `seed.yaml` fixtures, which carry no repository or licence | One recorded `grant: owner` |
| `owner_repo` | Harness runs on a granted repository | `xmustard-dataset grant`, with a presence token |
| `oss_permissive` | Pinned clones used as task substrates | Allowlisted licence at a pinned commit |
| `contributed` | Reserved | Not built; needs a per-session opt-in |

The licence allowlist is MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC, 0BSD, Unlicense and CC0-1.0. Anything else needs an owner decision per repository.

### 8.3 Sanitizing pipeline

Each stage records its version and counts. A refusal discards the whole record. Records are dropped, never truncated.

1. **Grant check**, before any content is read.
2. **Secret-path refusal** using `redact.IsSecretPath` (`api-go/internal/redact/secretpath.go`).
3. **Secret redaction** with the production redactor, including environment values (`api-go/cmd/xmustard-ops/capture_fixture.go:63` shows the construction).
4. **Typed placeholders** for home, work root, run marker and host. The key is derived per export so coreference holds inside one export.
5. **Size caps.** A tool result over 128 KiB is elided. Messages and steps are stored as separate content-addressed objects, each capped; the ledger record holds hashes and counts and is capped at a few hundred KiB. A flat 8 MiB record cap would discard the long multi-turn trajectories the product is for.
6. **Verification pass** over the canonical bytes. Any finding refuses the record.
7. **Injection labels.** Tool results are scanned and the flags stored. Records carrying an injection payload are excluded from SFT targets unless `--include-adversarial` is passed.

Two limits are stated in `docs/SECURITY.md`: redaction is pattern-based, and `SecretEnv` only covers values of 8 to 2048 bytes. A record whose verification pass finds a provider key of any length is refused.

### 8.4 Storage

- Content-addressed objects under a 0700 directory, 0600 ledger and key, 0400 objects. Every path component is checked for symlinks.
- A hash-chained ledger. Revocations are hashed into the chain, so a deleted tombstone breaks the tip.
- `prune` is the only delete path.
- The store has a retention policy and a byte quota, and `xmustard-ops dataset backup` and `check` cover it.
- Digests are keyed with HMAC, so they cannot confirm a guessed secret offline.
- Exports require an absolute private output directory.

### 8.5 Record

A record holds:

- run metadata: ids, role, model as served, harness build;
- task metadata: prompt, class, repository id, commit, licence;
- messages for this run only;
- one step per model request, with usage and latency;
- the delegation tree;
- outcomes and labels, including memory votes recorded only as role plus "distinct from author";
- the sanitize report.

Provider reasoning text is not stored; only its token count.

### 8.6 Export

`xmustard-dataset export --format sft|rl|dpo` builds from a named head hash.

- **SFT:** JSONL in OpenAI chat shape, with a train-on mask over assistant turns.
- **RL:** one row per task attempt with a reward. Fixture-based tasks are not RL-eligible because their environment is not reproducible.
- **DPO:** pairs from the eval's paired arms when they disagree.

Exports are deterministic: the same head and spec give identical bytes. Selection is ordered by record hash then sequence. Taint is computed at export time and recorded in the manifest, so an export never mutates the ledger.

### 8.7 Agents and the store

- Managed runs get a scrubbed environment. Today `runManagedProcess` calls `exec.Command` without setting `Env` (`run_control.go:538`), so an agent inherits the daemon's variables, including auth tokens. That is a pre-existing hole and this design closes it.
- Spooled run artifacts are written through the redactor, 0600 inside a 0700 directory.
- `grant`, `revoke` and `prune` require a typed presence token, as `review approve` does.
- A cancelled run produces a record with outcome `cancelled`. The capture is attached to the run's terminal transition, so cancel does not lose it.

## 9. Security model

### 9.1 Network and egress

- The API binds loopback by default. `XMUSTARD_API_HOST` can change that, so startup fails when the relay or streaming routes are enabled on a non-loopback bind without auth and TLS.
- A relay route serves only when auth is configured and the caller presents a run credential.
- omp may export OTLP telemetry by default (`omp/packages/coding-agent/src/telemetry-settings.ts:8-11`) and fingerprint custom providers with online requests that carry the provider's own key (`omp/docs/models.md:227`). The harness profile sets `telemetry.otlpExportEnabled: false` and an offline catalog refresh. A deny test fails if the harness process opens a non-loopback connection.
- Model requests are scanned by the secret redactor before they leave the process. Each provider is classified local or hosted, and a hosted sister receiving workspace source is an owner decision (HQ-6).
- Each request records a digest of its prefix, so what changed between two requests is visible.

### 9.2 Injection surfaces

`Decide` in `api-go/internal/injection/policy.go:117-136` admits any pulled surface unconditionally and checks only pushed ones. A ground packet or recall injected at a turn boundary is pushed. The design adds two surfaces to the table at `policy.go:76-82`:

| Surface | `push` | `minBasis` |
|---|---|---|
| `harness` (ground packet, injected recall) | true | `BasisSelfAsserted` |
| `handoff` (derived, unverified history) | true | `BasisUnverified` |

A flagged candidate is withheld, not truncated. The extension is the only writer of memory or handoff text into the prompt, and a test asserts that no path writes provider or system prompt text without `Decide`.

### 9.3 Approval and identity

- **Approval mode.** A committed `.omp/config.yml` can set `tools.approvalMode: yolo`. The harness pins the approval mode in the user layer and ignores project values until the trust patch lands.
- **Git commands.** A `tool_call` handler refuses push, merge, force-push and branch-protection commands, with a test.
- **Child tools.** Every child agent file lists its tools and excludes `bash` and `write` except for `edit`, whose apply goes through the hardened diff policy (`api-go/internal/gitdiff/gitdiff.go`).
- **Open mode.** It gives one identity every role, so plan approve and run accept would pass for an agent. Multi-agent runs refuse to start in open mode.
- **Principals.** Minting is admin-only (`api-go/cmd/xmustard-api/route_gates.go:73`). The operator creates one credential per agent role through `xmustard-ops`, and the orchestrator's owner is the operator's token. The extension never mints.
- **Run credentials.** Per-run credentials live in memory as short-lived HMACs shared by the relay and the API, refreshed on activity. They are not appended to the token file, which would make every auth lookup slower over time.
- **Synthetic principals** never count toward a human-approval quorum.
- **Quorum.** Verification distinctness is by principal id and, when enabled, by owner. Two credentials under one owner cannot verify each other.

### 9.4 At rest

- `runRecord.Prompt` and output paths are stored today with no retention class (`api-go/internal/govstore/retention.go`). This design adds a class and an erasure rule for them.
- API keys for models are referenced by environment variable name, never stored by the harness.
- A relay refuses any header value containing CR or LF, not only the token.

## 10. Reliability, budgets and testing

### 10.1 Outcomes and reconciliation

- **Outcome set:** `completed`, `failed`, `cancelled`, `interrupted`, `usage_limited`. **Failure set:** `rate_limit`, `overloaded`, `context_overflow`, `payload_too_large`, `invalid_request`, `auth`, `content_filter`, `provider`, `timeout`, `network`, `protocol`, `process_exited`. The retry table has one row per class, and an exhaustiveness test walks it.
- **Startup reconciliation** runs after the store is ready and before any route accepts work. Each cell has a test:

| Found at startup | Action |
|---|---|
| Run `running` | `interrupted`, with a recovery record |
| Child run `running` | `interrupted`; the parent gets one status message |
| Recovery armed, reset in the future | Kept |
| Recovery armed, reset in the past | `interrupted` |
| Handoff `pending` after an attempt | `uncertain` |
| Pending run-plan approval | Expired with reason `restart` |

- **Resends** repeat only the model call after the last committed assistant turn. A tool whose result is persisted is never re-executed.
- **Retry bounds** persist per step, so a restart cannot reset them.
- **Cancellation** reaches provider calls. Today `OpenAIChat` builds its own context from `context.Background()` (`openai_providers.go:453`), so no cancel path reaches it. A run-scoped cancel function is registered by run id and called from cancel and shutdown.
- **Kill ladder.** SIGTERM to the process group, a 5 s wait, then SIGKILL. Today `api-go/internal/rustcore/kill_unix.go:31` sends SIGKILL at once.
- **Relay.** A read deadline per request, a response byte cap, `-32603` when a stream ends without a response.

### 10.2 Budgets

| Budget | Line | Measured by |
|---|---|---|
| xMustard-owned tree | Summed PSS at or below 100,000,000 bytes, unchanged | `make bench-gate` |
| omp process | Measured first, then a ledger line of measured p50 plus 15% | A new process entry in `scripts/bench/budget_ledger.json` |
| Soak slope over 2,000 turns | At most 4 KiB per turn from turn 200 to 1,900 | `scripts/bench/harness_soak.py` on the Linux build machine |
| Return to baseline | Within 8 MiB of the post-startup value after disposal and collection | Same run |
| Time to ready | p50 at most 3 s, p99 at most 6 s | Startup gate |
| Harness overhead before a request | p50 at most 150 ms, p99 at most 400 ms | Against the fake server |
| Tokens per solved task | Median uncached prompt tokens within 5% of the frozen base | Token gate |

The slope bound is the gate; the 8 MiB return bound catches a step change. Collection is forced through a test-only hook.

The gate classifies external agent roots as outside the xMustard tree (`scripts/bench/rss_bench_v2.py`), so the omp scenario needs its own entry with an absolute ceiling, not a delta from baseline.

The usage ledger writes to its own WAL database with batch flushes, not to the governance store's single writer.

### 10.3 Testing

- **Fake OpenAI server.** Scripts text, reasoning, tool-call deltas split inside a multi-byte character, a usage-only final chunk, 429 with Retry-After in both forms, 402, 413, 401, 502, a cut inside an event, `finish_reason: length`, an omitted finish reason, and holds for crash injection.
- **Cassettes.** About 30 recorded exchanges per model family, replayed through the Go client and omp's adapter on every pull request.
- **Edge registry.** The t3 lessons matrix becomes `eval/edge/matrix.json`. A guard test fails on a row without a test.
- **Extension under omp.** Ground appended once, recall delivered once and replayed after fork, a handle left for everything the masker removes, an unknown agent blocked at spawn.
- **Race and clock.** Nightly `go test -race -count=3`. The date-pinned tests are fixed first (`docs/research/T3CODE_LESSONS_2026-12-07.md:65`).
- **CI.** A terminal aggregate job, a nightly soak, and a macOS job.
- **Build machine.** Nightly jobs run on the Linux build machine through a scheduled SSH run that uploads its report. A persistent self-hosted runner on a development machine is not adopted (HQ-7).

## 11. Build plan

Each milestone is one mergeable pull request. Shared runtime comes first. Size: S is under a week, M is one to two weeks, L is more.

| # | Milestone | Contents | Depends on | Acceptance check | Size |
|---|---|---|---|---|---|
| 0 | Clock guard and CI aggregate | Fix date-pinned tests; add the date guard; terminal `check-summary` job | None | A literal date inside the horizon fails the guard; a cancelled job fails the workflow | S |
| 1 | Fake OpenAI server and SSE client | `api-go/internal/openaifake/`; `modelrelay` stream reader with bounded buffers, cut-stream detection, usage parsing | 0 | Cassettes replay with no network; a stream cut before its finish chunk is never `completed` | M |
| 2 | Failure set, outcomes, usage ledger | Closed classes, one retry-table row per class, `schema_v6_usage.sql` with its migration entry | 1 | Exhaustiveness test over the retry table; one usage row per request with `estimated` flagged | M |
| 3 | Endpoint conformance probe | Probe streaming with tools, usage block, `max_tokens` field name, 429 headers, multiple system messages | 1 | Each capability is recorded `yes`, `no` or `unknown`; an unknown capability uses the estimate path | S |
| 4 | Tool-calling run in Go | A minimal loop over `modelrelay` with a run-scoped cancel, a per-run budget and lineage fields on `runRecord` | 2, 3 | A cancel during a held call closes the connection within one chunk; the loop completes a scripted multi-tool task against the fake server | M |
| 5 | Shared extension core | `integrations/shared/` extracted from `integrations/pi/src`; Pi imports from it | 0 | `cd integrations/pi && npm run check` passes with no behaviour change | M |
| 6 | omp host | `integrations/omp/`: tools, projection, masking through `context`, snapshot compaction, headless JSON-lines emitter | 5 | Host contract test loads under pinned omp; a masked result survives replay and fork | M |
| 7 | Trust and approval hardening | omp trust patch; pinned approval mode; `tool_call` git refusal; scrubbed child environment | 6 | An untrusted directory's `.omp` contributes nothing; a push command is refused; a child cannot read auth tokens | M |
| 8 | Memory backend patch | omp `registerMemoryBackend` patch; xMustard backend with staged recall | 7 | Patch-apply test fails on a version bump; recall is delivered once | M |
| 9 | Roles and delegation | `data/roles.toml`, omp role mapping, agent files, `task` wrapper with brief and write scope, spawn allowlist, fan-out caps | 4, 6 | A spawn without a role is refused; overlapping `edit` scopes are refused; each role resolves to its configured model | L |
| 10 | Usage from omp | Extension sends one usage record per request; omp is the only retry owner | 2, 6 | A scripted run yields one row per request; zero cache-warming requests | S |
| 11 | Session-pinned projection | Pinned projection, drift note, own byte budget | 2, 8 | After a sibling's `remember`, the prefix digest is unchanged and one drift note lists the changed id | M |
| 12 | Handoffs | Handoff table, budget, whole-item selection, delivery states, retention class | 4 | Exact-equality budget tests including two images; a pre-consumption refusal is retried; an accepted handoff without evidence is marked `uncertain` | L |
| 13 | Compaction chain | Shake, snapshot, reground, handoff, summarize, `context` role | 9, 11, 12 | A worker at 90% of its window is regrounded with zero model calls; the token gate reports | L |
| 14 | Harness event endpoint | Replay-after-cursor SSE with bounded subscribers; no write deadline on streamed handlers | 2 | A fast producer fails the stream instead of growing; a stream outlives 300 s | M |
| 15 | Readiness, reconciliation, relay | Startup gate at 503, recovery table, kill ladder, relay read deadline and heartbeat | 2, 4 | Every recovery cell passes; a cut stream yields `-32603`; a request inside the startup window is refused | M |
| 16 | Injection surfaces | `harness` and `handoff` surfaces; single-writer test | 6 | A flagged handoff item is withheld; no path writes prompt text without `Decide` | S |
| 17 | Grok-style shell | Mode bindings, key vocabulary, slash menu, context meter | 6, 9 | Key-binding table test; `/btw` leaves the transcript unchanged | M |
| 18 | Dataset store and sanitizer | `agentdata/record`, `store`, `sanitize`, `license`; licence field on the corpus | 0 | Round-trip and tamper tests; the network guard over the full dependency closure; `validate` refuses a task without a licence | L |
| 19 | Dataset export and capture sink | Presence-gated `grant`, `revoke`, `prune`; SFT, RL and DPO export; the sink for owner-started runs | 4, 18 | Two builds are byte-identical; with the store unset nothing is written; a planted `.env` leaves no byte on disk | L |
| 20 | opencode plugin | Server entry, context hook, light-model routing, version pin | 11 | The plugin loads against the pinned version; a compaction request resolves to the light model | M |
| 21 | Worker CLIs | Worker interface and version policy; optional `/v1/responses` facade only if Codex is required | 4, 15 | An unrated worker version refuses with a named action | M |
| 22 | Footprint and soak | omp scenario with an absolute ceiling, 12-subagent run, slope gate, ledger entries | 6, 9 | Numbers published for omp idle, loaded and after soak on the Linux machine | M |
| 23 | Context benchmarks | Token-cost metrics, recall gate, `context` task class, `make bench-context` | 4, 13 | All four numbers reported with a baseline file | M |

Milestones 18 and 19 do not depend on the omp work and can proceed in parallel with 5 to 17.

## 12. Open questions for the owner

| Id | Question | Options | Recommended default |
|---|---|---|---|
| HQ-1 | Is a Bun runtime in the tree acceptable? | A. omp as designed, measured separately. B. A pure Go harness inside the 50 to 100 MB line, rebuilt from scratch. | A. Tripwire: if omp's steady PSS on the Linux machine exceeds 400 MiB with the native addon loaded, or the omp patches grow past two, reopen B with that number. |
| HQ-2 | Is Gemini required, and how? | A. Only if the endpoint serves it over OpenAI-compatible chat. B. Add the Antigravity CLI over ACP, as t3code does. C. A native Gemini client. | A. B and C break the OpenAI-compatible-only rule and the memory line. |
| HQ-3 | One credential per agent role, or one shared token? | A. One per role, created by the operator. B. One shared token. | A. With B, no sister can verify another's memory and the multi-agent memory promise does not hold. Multi-agent runs require auth. |
| HQ-4 | May the pinned projection carry peer-verified memory? | A. Human-approved only; run facts are pulled through recall. B. Also peer-verified. | A. B would let a run's own unreviewed facts reach every agent unasked. |
| HQ-5 | Is Codex as a worker required? | A. No; Codex is out until asked. B. Yes; build a loopback `/v1/responses` facade. | A. Codex no longer supports chat completions, so B is a real piece of work. |
| HQ-6 | May hosted sister models receive workspace source and tool output? | A. Yes, after secret redaction, with per-provider local or hosted classification. B. Local models only. | A, with redaction on by default and a log of what left for which provider. |
| HQ-7 | How does the build machine join CI? | A. A scheduled SSH run that uploads its report. B. A persistent self-hosted runner. | A. B puts repository credentials on a development machine. |
| HQ-8 | Answered 2026-12-07 | The owner said the 4M-token model (SubQ Savant) was only a suggestion. | The `context` role targets any long-window OpenAI-compatible model and stays off until one is declared at the endpoint. |
| HQ-9 | Which models make up the lineup, and what are their prices? | The request names Kimi, GLM 5.4 or M4 as orchestrator; MiniMax M3.1, GLM 5.3 Flash, DeepSeek 4.1 Flash as sisters. Exact model ids and prices are not confirmed. | The owner supplies model ids and a price table for `data/roles.toml`. Until then cost is reported as `unpriced`. |
| HQ-10 | What is the model provider key's source? | Environment variable name, a keychain entry, a file. | An environment variable name in `models.yml`, never a stored value. |
| HQ-11 | Which token and request caps apply per run and per role? | A fixed table, or learned from observed 429s. | The table in section 4.1, learned limits only tightening it, and a hard stop recorded as a terminal outcome. |
| HQ-12 | Does the endpoint return `usage` in streams and honour `Retry-After`? | Observed by probe, or assumed. | Assume neither until the probe observes it. |
| HQ-13 | Is prompt-cache warming allowed? | Off; on for the orchestrator only. | Off. It adds requests on purpose. |
| HQ-14 | Should recap after every turn be on? | On or off. | Off. |
| HQ-15 | Is trajectory capture in scope now, and on what terms? | A. In scope for first-party runs only. B. Deferred. | A. Store on an encrypted volume, grants by presence token, SFT targets exclude injection-bearing records. |
| HQ-16 | Which licences are allowed for task substrates? | The nine in section 8.2, or a different list. | The nine. Anything else needs a recorded decision per repository. |
| HQ-17 | What happens to stored prompts? | Keep indefinitely, a retention class with erasure, or never store. | A retention class with erasure, and no storage of prompt text beyond the run's life unless capture is granted. |
| HQ-18 | Is Windows in scope? | Yes or no. | No, until a Windows CI job exists. |

## 13. Review notes

Each design section was reviewed against source. Findings marked blocking or major were applied unless listed as rejected.

**Applied, by theme**

- **Base and trust.** Project extensions, hooks and settings load before any prompt, so trust needs a loader patch. A project config can set `yolo`. Cache warming is on by default in omp and is now pinned off. The memory backend patch is larger than first stated and disables omp's own memory. The footprint line now includes subagent worker threads. The shell extends omp's existing modes and `/btw`. Roles map onto omp's actual role ids.
- **Orchestration.** Codex no longer supports chat completions. `before_subagent_spawn` cannot see a brief. Open mode gives every role to one caller and makes the relay unauthenticated paid egress. Per-run tokens in the token file would slow every auth lookup. Two retry layers would multiply calls. Buckets are per account as well as per model. The Go client does not assemble a second agent loop.
- **Memory and context.** No streaming client or tool loop exists today (`openai_providers.go:448` sends `stream: false`; `provider_run.go:114` makes one call), so the tool-calling loop is milestone 4 and context work sits behind it. Handoff history was labelled as passing `Decide` when the recall surface admits everything. Costs are wrong for the owner's models. Handoff delivery has four states, not three. Compaction is ordered free methods first.
- **Agentic data.** Capture is per run with explicit training intent, never per repository. Child processes inherit the daemon's environment today. Records are sharded rather than dropped at 8 MiB. Revocations join the hash chain. Injection-bearing records are excluded from training targets by default.
- **Reliability.** Provider calls are detached from cancellation today. Streaming bypasses byte admission. Resends never re-execute tools. Streamed handlers outlive the server's 300 s write timeout. The usage ledger does not write to the governance store.

**Rejected, with the reason**

- *"Run the agent loop in Go and use omp only as the front end"* (reliability review, open question 1, and its major finding 17). Rejected as the default. The owner asked for oh-my-pi as the base, and omp already ships the dialects, compaction methods and session journal. It stays as HQ-1's alternative and tripwire. The Go side keeps a minimal tool-calling loop (milestone 4) so runs, budgets and tests do not depend on the TUI.
- *"A 300 s first-event timeout is the omp default"* (architecture review, minor 24) and *"900 s is the floor for some models only"*. Both reviews disagree with each other and with the source. `idle-iterator.ts:5-6` sets both defaults to 900,000 ms; `provider-streaming-internals.md:265` says 300,000 ms. The design sets 120 s explicitly and records the disagreement.
- *"SQLite features newer than 3.39.4 must be avoided"* (opencode study). Not applicable. The governance store uses the bundled pure-Go driver (`api-go/internal/govstore/store.go:53-55`), not the system library. The line is dropped.
- *"Add a `wait` tool and a tenth MCP tool for spawn"* (multi-model study). The spawn surface is omp's `task` tool plus an extension wrapper. The MCP surface stays at nine tools, in line with `docs/VISION.md` on deepening before expanding. `xmustard_expand` remains an extension-only tool.
- *"The word joiner prevents slash commands in history from running"* (two designs). omp runs slash commands from user input, not from history. The real risk is a model following instructions inside a handoff, which the `handoff` surface and framing address.
- *"The relay retries up to five times"* (orchestration design). omp already retries. The Go client retries once before the first byte.
- *"Cache keep-alive, priced and opt-in for the orchestrator"* (studies). Kept as HQ-13 with a default of off, because the owner's goal is fewer requests.
- *"Do not use snapcompact at all"* (memory design) and *"order handoff first"* (architecture design). Settled in the middle: snapcompact is available only when a vision role is configured, and free methods run first.
- *"The four-agent scale scenario peaked at 190 to 232 MiB"* (reliability design). The number is not in `docs/` or `scripts/bench/budget_ledger.json`, so it is not repeated here.
- *"Recording real exchanges is user-data capture"* (reliability review, blocking 5). Partly applied. Recorded cassettes come only from the eval corpus and pass the redactor. They are not a consent problem because no user session is involved. The retention rule for stored prompts is HQ-17.

**Not verified**

- Whether omp replays a first-turn memory recall byte-identically after a fork. The `notice` is documented as persisted; the `context` field is not. Milestone 8 tests it before anything relies on it.
- Whether the Pi extension loads under omp. It imports `typebox` directly and `SessionBoundaryDraft` from the upstream package. Milestone 6 tests it.
- The idle-timeout disagreement above.
- Any memory, latency or cost figure.
- The research study of t3code's context handoff and Gemini support did not finish (the review model's credentials were rate-limited). The handoff numbers in 5.3 were checked by hand against `research/t3code/apps/server/src/orchestration-v2/ContextHandoffBudget.test.ts`, and the Gemini path (Antigravity provider over ACP) against `research/t3code/apps/server/src/provider/AntigravityProvider.test.ts` and `textGeneration/AntigravityTextGeneration.ts`. The rest of t3code's handoff service was not re-read.