# xMustard agent harness — design for owner review (2026-12-07)

Status: revised 2026-12-07 to inherit the reference decisions; still nothing built. Only the owner questions no reference can answer remain in section 12.

Paths are relative to the repository root. `omp` is the oh-my-pi checkout at `research/oh-my-pi` (19.4.7), `research/opencode` is 2.4.5 and `research/t3code` is 0.1.14. Existing-code claims were checked against files opened on 2026-12-07 and cite a file; where a reference has decided something, this design follows it and cites the file. Nothing was run, so no memory, latency or cost number below is a measurement.

## 1. Summary

**What the owner asked for, and where it is answered**

| Request (2026-12-07) | Section |
|---|---|
| Own coding API, OpenAI-compatible only | 2, 4.4, milestone 3 (conformance record) |
| One large orchestrator (Kimi, GLM-5.4 or MiniMax M4) delegating to sisters (MiniMax M3.1, GLM-5.3 Flash, DeepSeek V4.1 Flash), plus an optional long-context model | 4.1, 4.2, 4.5, HQ-9 |
| Cheaper through efficient requests and tokens, not throttling | 4.3, 4.4, 5.1, 5.4, 5.5 |
| Lightest engine, no memory leaks, stable base | 3.2, 10.2 |
| State-of-the-art memory that supports streaming | 4.4, 5, 5.8 |
| Base oh-my-pi, opencode and t3code; inherit the decisions they already made | Inherited decisions, 3, 6, 7 |
| Learn from t3code's provider adapters and context handoff | 5.3, 7.3, Inherited decisions |
| Agentic training data without any user data, on a secure system | 8, 9 |
| Three harness shapes: own CLI, a harness driving existing CLIs, an eval harness | 6, 7.3, 5.8 and 8.2 |

- **Base:** oh-my-pi (omp) is the agent runtime, pinned by version and driven as configuration plus one extension; no fork and no patches. xMustard stays a local service (Go API on `127.0.0.1:8042` plus the Rust core) that omp reaches through that extension and other agents reach through MCP.
- **Models:** one OpenAI-compatible endpoint for the harness's own calls; a large orchestrator delegates by role to lighter sisters, and an optional long-window model acts as context librarian.
- **Efficiency and streaming:** fewer, smaller requests by structure (stable cache prefix, whole-item handoffs with recovery pointers, omp's compaction methods), never throttling. Transport, watchdog, truncation and cancellation are omp's, inherited not re-specified.
- **Memory:** xMustard's propose, verify, promote, recall, recheck lifecycle is kept, in omp's recall shape: the first-turn block is written to the session once, so resume, fork and switch resend it unchanged and the prompt cache stays stable.
- **UX and ecosystem:** omp's TUI, modes, keybindings and hooks are the interaction model. opencode v2 users get xMustard as a provider, an MCP server and a plugin; Codex, Claude Code, Gemini, OpenCode and Grok are driven through t3code-style adapters.
- **Agentic data:** trajectories come only from first-party runs (evals, granted repositories, synthetic tasks); user sessions are never a source and the sink does not exist without a grant.

The deliberate cost is a Bun runtime in the process tree: xMustard keeps its 50 to 100 MB line and omp is measured as its own line.

## Inherited decisions and deviations

Where the three references disagree, omp wins for the agent runtime (agent loop, providers and dialects, retries, streaming, compaction, subagents, sessions, TUI, settings); opencode wins for ecosystem conventions (config roots and formats, agent and skill files, plugin hooks, permission config, small-model routing, models.dev pricing); t3code wins for driving other CLIs, multi-provider orchestration, context handoff and provider switching, and server reliability (readiness, reconciliation, outcome sets). A deviation is allowed only when an owner constraint or an xMustard invariant in `AGENTS.md` forces it; the table after the decisions lists every one.

**Inherited decisions**

| Area | Decision | Source |
|---|---|---|
| Runtime | omp's turn loop, `TurnRecovery`, transport and JSONL session tree; an interrupted tail gets a synthetic `aborted` message and unknown-outcome tool results, and `--restore` retries the turn. | `omp/docs/session.md:437`, `omp/docs/non-compaction-retry-policy.md:3`, `omp/docs/session-operations-export-share-fork-resume.md:474-507` |
| Delegation | One `task` tool, flat or batch; below 9 in flight runs stay on the caller's thread, then `floor(log2(n/9))+1` workers capped at `task.workerThreads` (4), 100-300 MB each, 60 s idle exit; depth 1, concurrency 32; results pushed as `async-result`; `wait` blocks. Isolation is per item, opt-in. | `omp/packages/coding-agent/src/thread/subagent-worker.ts:49-80`, `omp/packages/coding-agent/src/task/settings.ts:444-448,540-544`, `omp/docs/tools/task.md:86,133` |
| Roles | Frontmatter markdown under `~/.omp/agent/agents/` and `.omp/agents/`, first-wins; `model: "@role"`; `modelRoles` in `config.yml`; `tiny` resolves through `@smol` when unset, and `memory` through `@tiny`, then `@smol` if `tiny` is also unset (`omp/packages/coding-agent/src/config/model-resolver.ts:1374-1379`); `:thinkingLevel`. Small-model title routing prefers gpt-luna, gemini-flash-lite, gemini-flash, claude-haiku. | `omp/docs/task-agent-discovery.md:56-70`, `omp/docs/models.md:975-994`, `omp/packages/coding-agent/src/config/model-resolver.ts:1361-1379`, `research/opencode/packages/core/src/model.ts:329-341` (family order), `research/opencode/packages/core/src/session/context.ts:127-161` (title-selection flow) |
| Providers | YAML `models.yml` with a `providers:` map, `baseUrl`, `api`, `type:`; OpenAI-compatible is first-class. `compat` covers token field, streaming usage, system messages and reasoning; no model-name conditionals in TS. | `omp/docs/models.md:22-43,167-194`, `omp/docs/provider-compat-reference.md:21-32,124-126`, `omp/AGENTS.md:184-196` |
| Retries | 10 retries, 500 ms base, 8,000 ms gap cap, jitter; a hint may extend the cap and a delay past 300,000 ms with no switch fails fast. No retry on overflow, usage preflight, thinking-block rejection, a hard error with no fallback, or a replay veto. | `omp/docs/non-compaction-retry-policy.md:25,42-54,71,112-138` |
| Streaming | In-repo SSE; malformed framing errors and never resumes mid-chunk; watchdogs 900,000 ms (code beats the doc's 300,000); truncation is `length`; `signal` reaches the request; caller abort `aborted`, watchdog `error`. | `omp/docs/provider-streaming-internals.md:230-233,237-246,265-286`, `omp/packages/ai/src/utils/idle-iterator.ts:5-6` |
| Compaction | Order `remote, snapcompact, handoff, shake, soft`; reserve `max(15%, 16,384)`; trigger capped at 690,000; `keepRecentTokens` 20,000; summarizer candidates by the session model's `compactionModel`, then the active model, then the built-in chat roles (`CHAT_MODEL_ROLE_IDS` only, never a custom `modelRoles` entry), then the largest-context model. Prune first (protect 40,000, save 20,000, floor 50, exempt `skill`). | `omp/docs/compaction.md:542-546,555`, `omp/packages/coding-agent/src/session/compaction-methods.ts:44-51`, `omp/packages/agent/src/compaction/pruning.ts:77-82,292`, `omp/packages/coding-agent/src/session/session-maintenance.ts:4200-4252`, `omp/docs/models.md:346` |
| Extensions | Factory over `ExtensionAPI`; `tool_call` fails closed; 2 s shutdown. Four approval modes with `yolo` default, tiers, `restrictedFolders`, `yolo` subagents; `git push` is ordinary; no trust prompt; an operator `bash.patterns` deny cannot be loosened by a project allow (`omp/docs/settings.md:246`). | `omp/docs/extensions.md:19-38,608-618`, `omp/docs/approval-mode.md:5-14,24-29,52-67,112,115-121,217-219`, `omp/packages/coding-agent/src/tools/bash.ts:182-226` (critical patterns, no git rule) |
| MCP, memory | stdio, Streamable HTTP, legacy SSE; `mcp__<server>_<tool>`; daemon-hosted; `enableProjectConfig: false`. Recall is a first-turn `<memories>` block plus a `memory_recall` entry, resent unchanged; 5,000-token and 8-recall limits. | `omp/docs/mcp-config.md:149-232,580`, `omp/docs/mnemosyne-memory-backend.md:24,42,59,62` |
| Opencode | `opencode.json(c)`, `.opencode`, `.claude`, `.agents`; agent markdown; hooks (`context`, `compaction`, `title`, `experimental.model.resolve`); last-match permissions with a saved-approval fallback; models.dev prices with overrides. | `research/opencode/packages/core/src/config/discovery.ts:88-107`, `research/opencode/packages/plugin/src/effect/session.ts:209-225`, `research/opencode/packages/core/src/permission/policy.ts:93-103` |
| Handoffs | 16,000-token default (1,024-64,000); allowance `min(byte cap, window − occupancy − prompt − attachments − reserve)`; priority last user, last assistant, first user, latest activity, newest-first; images 8,192, others 4,096; omitted items read on demand; delivery is `pending`, `injected` or `inline`; retrying a delivery whose handoff is already recorded `pending` against that native thread fails with `ContextHandoffDeliveryUncertainError` ("replace the native thread before retrying") and the record stays `pending`. | `research/t3code/packages/provider-core/src/server/handoffBudget.ts:15-20,104-146,278-322`, `research/t3code/apps/server/src/orchestration-v2/ContextHandoffDelivery.ts:132-141,168-174`, `research/t3code/packages/contracts/src/orchestrationV2.ts:1418-1426` |
| Workers | t3code adapters: Codex app-server JSON-RPC, Claude via the Agent SDK, generic ACP, OpenCode over HTTP, and Grok Build through the `cursor` driver, which bundles `@cursor/sdk` 1.5.5. | `research/t3code/apps/server/src/orchestration-v2/Adapters/CodexAdapterV2.ts:102-104`, `research/t3code/apps/server/src/orchestration-v2/Adapters/ClaudeAdapterV2.ts:54-75`, `research/t3code/docs/user/providers-acp.md:5`, `research/t3code/packages/provider-cursor/src/client.ts:7-10`, `research/t3code/packages/provider-cursor/package.json:56` |
| Reliability | Ready gate; startup terminalizes non-terminal runs and their attempts as `cancelled` with t3code's restart detail, retires lost-provider effects, resends at most 3 times; t3code's run and task status sets. | `research/t3code/apps/server/src/serverRuntimeStartup.ts:103-146` (`makeCommandGate`: `awaitCommandReady`, `signalCommandReady`), `research/t3code/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts:62,329,489` (`MAX_RESENDS`, restart detail), `:694-720` (non-terminal runs and attempts become `cancelled`), `:1112-1197` (reconcile pass), `research/t3code/packages/contracts/src/orchestrationV2.ts:793-804` |
| Tests | No sleeps, polling, per-test timeouts or retries; await the event or a `Deferred`; replay fixtures run through the real adapter and projections with a completeness check. | `research/t3code/docs/internals/15_testing.md:7-27`, `research/t3code/apps/server/src/orchestration-v2/testkit/ProviderReplayFixtures.ts:26-48` |

**Deviations**

| Deviation | Forcing constraint |
|---|---|
| The harness refuses agent `git push`, `git merge`, force-push and branch-protection commands even though omp's default approval mode is `yolo` and `git push` is an ordinary `exec` command there. The primary lever is `tools.approval.bash: deny` supplied by a `--config` overlay or a runtime override, which outrank project config (`omp/docs/settings.md:124-136`); a `tools.approval` record in the global config is not enough, because project config deep-merges over it and can set `bash: allow` (`omp/docs/settings.md:295-329`). omp honours `tools.approval` in every mode and a user `deny` always denies (`omp/docs/approval-mode.md:72-98`). Denying all bash satisfies the merge-authority constraint. If bash must stay available, the deny becomes concrete anchored, case-sensitive `bash.patterns` globs (`*` is the only wildcard, and wrappers such as `env git push` are not unwrapped, so the rules are not containment; `omp/docs/settings.md:196,217`, `omp/packages/coding-agent/src/tools/bash.ts:233-236`) for every enumerable shape, starting with `git push*`, `git * push*`, `git merge*`, `git * merge*`, `git * --force*` and `git * -f*`, with `deny` also checked per tokenized segment (`omp/docs/settings.md:244`); the harness then adds a `tools.approval.eval: deny` because `bash.patterns` does not apply to the same command run through `eval` (`omp/docs/approval-mode.md:121`), and a `tool_call` refusal as the backstop for shapes the patterns miss. | Owner constraint: the human is the final merge authority. |
| The harness turns off omp's opt-in OTLP export and the consent-gated Auto-QA push, and ships no product analytics of its own. | Owner constraint: no user data. Any future telemetry is opt-in and content-free. |
| The harness sets `providers.cacheWarming: off` instead of omp's `idle` default, so a harness session sends no cache-warming model call, which would otherwise continue at a 15% continuation probability for 30 minutes after the last real request (`omp/docs/settings.md:1212`). | Owner constraint: cost, and the no-unconfigured-egress rule in 9.1 (a warmer is a model request that leaves the machine). |
| Clean shutdown keeps xMustard's existing `interrupted` record for each live run, while t3code's reconcile pass runs on its `shutdown` trigger too and writes `cancelled` (`research/t3code/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts:255-262,694-703`). Only the startup case of a run still `running` follows t3code's `cancelled` rule. | xMustard invariant: `ShutdownInFlight` already persists `interrupted` before signalling (`api-go/internal/workspaceops/shutdown.go:55-63`) and `interrupted` is a terminal status (`api-go/internal/workspaceops/run_control.go:159-166`); rewriting that writer is outside this design. |
| xMustard's verified memory lifecycle replaces omp's five memory backends (`memory.backend: off`); the extension injects xMustard's own recall. | xMustard invariant: propose, independently verify, recall and recheck shared memory. |
| omp reaches xMustard over loopback HTTP rather than in-process, so the Go and Rust state do not live inside a TUI process. | xMustard invariant: local, no Docker, and a measurable per-process footprint (`AGENTS.md`, `scripts/bench/rss_bench_v2.py`). |

Worker CLIs are not a model wire format: driving Codex, Claude Code or an ACP agent through its own adapter is a transport to another agent, not a second dialect for xMustard's own calls.

xMustard's own (no reference covers them): the verified memory lifecycle and its approval rule; the pinned-projection policy; the injection surfaces; the usage ledger; run lineage; the agentic data pipeline; the nine MCP tools and `xmustard_expand`; the `interrupted` status a clean shutdown persists for a live run and the `interrupted` recovery record for a usage-limit reset that already passed.

## 2. Constraints and non-goals

**Constraints carried from the repository and the owner's request**

- OpenAI-compatible chat completions streaming is the only model wire format for the harness's own calls (owner request, 2026-12-07).
- Local, no Docker, and roughly 50 to 100 MB for the xMustard-owned tree, gated at summed PSS of 100,000,000 bytes (`AGENTS.md`, `scripts/bench/rss_bench_v2.py`).
- The human is the final merge authority; agents never merge or push (`api-go/internal/workspaceops/merge_approval.go`), and plan approve/reject and run accept stay role-only (owner decision, 2026-12-06).
- No data from users; training data comes only from first-party runs unless a user opts in.
- Model and provider policy lives in data, not Go or TypeScript string matching (omp `AGENTS.md`, "Model/Provider Policy Lives in KDL"). Validation refuses rather than clamps.
- The governance store's SQLite features are the bundled `modernc.org/sqlite`'s (`api-go/internal/govstore/store.go:53-55`), not the system library's.

**Non-goals**

- Forking omp or patching it. Everything needed is configuration or the extension API; section 3.4 says which levers do the work.
- A Gemini API client. t3code has none: its Gemini models arrive through the Antigravity CLI over ACP, a bring-your-own-subscription shape. Gemini reaches this harness as a worker only if the owner asks for that adapter (HQ-2).
- Re-implementing the opencode server protocol in Go.
- A Responses API facade. t3code drives Codex over its app-server protocol on stdio, which is the inherited adapter.
- Replacing omp's compaction method order, retry policy, watchdogs or approval modes with xMustard numbers. Those are configured, not re-specified.
- A resident embedding or summarizer model in the process tree.
- Throttling as the efficiency method.
- Windows support until a Windows CI job exists (HQ-18).

## 3. Architecture and base

### 3.1 Decision

omp is the agent runtime, pinned and driven by configuration plus one extension. xMustard stays a service.

| Layer | Runtime | Owns | Processes |
|---|---|---|---|
| Agent loop | Bun/TypeScript, omp pinned | model requests, SSE, dialects, tool loop, session journal, compaction, subagent sessions, TUI, RPC and print modes | 1 per interactive session |
| Memory, grounding, governance | Go (`xmustard-api`) | nine MCP tools, verified memory, ground packets, evidence handles, budgets, injection policy, run records, usage ledger, grants | 1 resident |
| Index and graph | Rust (`xmustard-core`, `xmustard-relay`) | code index, search, impact, watcher, stdio relay | 1 worker, 1 relay per stdio client |

The Bun-Go boundary is loopback HTTP, never in-process: Bun is the largest process in the tree regardless, so Go state must not depend on a TUI users close and fork; the budget gate attributes memory by process role (`scripts/bench/rss_bench_v2.py`); and the same API already serves Claude Code, Codex, Cursor, opencode and Pi (`integrations/{claude-code,codex,cursor,opencode,pi}`).

Alternatives considered:

| Option | Why not the default |
|---|---|
| Fork omp | `coding-agent/src` is about 2,254 files; every upstream fix becomes a merge. Configuration and the extension API cover the needs. |
| opencode v2 as base | Strong plugin API, but no in-band tool-call dialects for Kimi, GLM, MiniMax or DeepSeek, which omp has (`omp/packages/ai/src/dialect/factory.ts`). |
| A pure Go harness inside xMustard | Fits the 50 to 100 MB line but rebuilds streaming parsing, compaction, session trees and a TUI. Revisit only on the footprint tripwire. |
| xMustard as MCP server only | Works today through `rust-core/src/bin/xmustard-relay.rs`, but MCP alone cannot inject a ground packet into the first turn, replace context or gate a spawn. |

### 3.2 Process model and footprint

- Sisters, summarizers and the long-window model are remote HTTP streams plus run records, never child CLIs or in-process runtimes, so more agents add no processes.
- Subagents follow omp's placement rule (9 in flight before a worker, one more per doubling, `task.workerThreads` default 4, 100-300 MB each, 60 s idle exit; `omp/packages/coding-agent/src/thread/subagent-worker.ts:49-80`). The harness keeps those defaults and accounts for workers inside the omp line.
- The xMustard-owned tree keeps its existing budget; omp is measured as its own line after measurement (section 10). Every streamed body, SSE line buffer and subscriber queue is admitted against a budget scope before allocation.

### 3.3 Components on the xMustard side

| Component | Path | Change |
|---|---|---|
| omp extension | `integrations/omp/` (new) | Pins `@oh-my-pi/pi-coding-agent`; shared logic moves from `integrations/pi/src/` to `integrations/shared/`, so Pi 0.87.1 and omp 19.4.7 are thin hosts over one core. |
| omp profile | `integrations/omp/profile/` (new) | The user-layer `config.yml`, `models.yml`, agent files and keybindings. Inherited behaviour is selected here, including `modelRoles`. |
| Streaming client | `api-go/internal/modelrelay/` (new) | xMustard's path for eval and headless runs: SSE `chat/completions` with tools, a bounded reader, usage from the final chunk, no retries. Reuses the dial guard in `api-go/internal/workspaceops/openai_providers.go`. |
| Usage ledger | `api-go/internal/govstore/usage.go`, `schema_v6_usage.sql` (new) | One content-free row per model request, registered in `api-go/internal/govstore/migrate.go`. |
| Lineage and handoffs | `api-go/internal/workspaceops/{run_control,workspace_reads}.go`, `api-go/internal/govstore/handoffs.go` (new) | `runRecord` gains `ParentRunID`, `Role`, `Budget`, `Outcome`, `FailureClass`; handoffs get a table and event log separate from the per-session immutable `session_events` (`api-go/internal/govstore/schema.sql:350-353`). |
| Readiness, fake server | `api-go/cmd/xmustard-api/reconcile.go`, `api-go/internal/openaifake/` (new) | Reconciliation runs after store readiness and before routes accept work; a scripted SSE upstream on loopback port 0 serves tests. |
| Dataset tool | `api-go/cmd/xmustard-dataset`, `api-go/internal/agentdata/` (new) | Section 8. |

There is no second role table; `data/roles.toml` is dropped.

### 3.4 Configuration instead of patches

The draft's two omp patches become inherited levers:

1. **Memory.** `memory.backend: off`. The extension delivers xMustard recall itself in omp's recall shape (section 5.2), so no backend registration is needed; omp's backends are a closed set of five anyway (`omp/docs/memory.md:3-11`).
2. **Trust and approval.** Launch with `--trusted-extension <absolute-path>` so only that module loads, set `mcp.enableProjectConfig: false`, and put the merge deny in the operator layer, supplied by a `--config` overlay or a runtime override so project config cannot re-widen it (section 9.3). `--trusted-extension` governs extension module files only: project `config.yml`, agent markdown and skills keep their own discovery, and the flag is not a whole-process isolation switch (`omp/docs/extension-loading.md:128-145`). The README states the residual risk.

If a future need cannot be met this way, a patch is a new design decision, not a default.

### 3.5 What the extension does

| omp event | xMustard action |
|---|---|
| `session_start` | Resolve tools for the caller and call `setActiveTools`, as `integrations/pi/src/index.ts` does. |
| `before_agent_start` | Fetch the ground packet and recall and stage them for the turn; skip `reason: "revive"`. Nothing rewrites the base system prompt, so the prefix stays byte-stable (`omp/docs/extensions.md:672-680`). |
| `context` | Rewrite older tool results for masking; replacements chain without rewriting persisted history (`omp/docs/extensions.md:652`). |
| `tool_result` | Capture, project and mask, with an `xm1.` evidence handle for everything removed. |
| `tool_call` | Validate the `task` brief and write scope before a spawn; refuse push, merge, force-push and branch-protection commands. |
| `session_before_compact` | Return the deterministic snapshot when its recovery promise holds; otherwise return nothing so omp's own method runs. |
| `before_subagent_spawn` | Allow only the designed agent definitions. The event carries the agent, model role and patterns but no task text (`omp/docs/extensions.md:757`), so the brief gate sits in `tool_call`. |
| `after_provider_response`, `message_end` | Send one usage record per model request to the API; omp owns model calls, so omp is the usage source. |
| `session_shutdown` | Flush pending usage and ledger rows within the 2 s budget (`omp/docs/extension-loading.md:361-369`). |

The generated tool table covers ten tools: the nine MCP tools and `xmustard_expand`, which `integrations/pi/src/index.ts:94` registers separately.

## 4. Multi-model orchestration

### 4.1 Roles

The orchestrator names an agent, never a model id. Agent frontmatter selects an omp role (`model: "@role"`) and `config.yml` binds the role to a provider and model.

| Agent | omp selection | Tools | Notes |
|---|---|---|---|
| `orchestrator` | `default` | read, task, remember | Plans and delegates |
| `edit` | `smol` (bound to a sister) | ground, search, explain, impact, apply | Isolated checkout when several run at once |
| `locate` | `modelRoles.locate` | ground, search, explain, impact | Read-only; second sister |
| `summarize` | `compactionModel` on the orchestrator's `models.yml` entry | none | omp's compaction request; xMustard's own summaries are a side call with their own model |
| `verify` | `slow` | read, test command | Separate principal |
| `review` | `modelRoles.review` | read | Per config; third sister |
| `context` | custom `modelRoles` entry | none | Long-window model, optional |
| `tiny` | `tiny` | none | Title, side question |

One role is one model slot, so several sisters means one custom `modelRoles` entry per sister agent (the mechanism already used for `context`), selected by that agent's frontmatter `model: "@role"`; the built-in `smol` slot can be one of them, but it is also the fallback of `tiny` and `widget` and the default prewalk target, so binding it to a sister moves those workloads too, while a custom entry does not (`omp/docs/models.md:984,993-995`, `omp/docs/task-agent-discovery.md:50`). An agent's frontmatter `model:` may instead name a concrete selector or an ordered list (`omp/docs/task-agent-discovery.md:44`). Assigning the named lineup to those entries is HQ-9.

`compactionModel` is not one of these roles: it is a per-model option in `models.yml` (`omp/docs/models.md:346`) and is absent from `CHAT_MODEL_ROLE_IDS` (`omp/packages/coding-agent/src/modes/view-model/overlays/model-browser.ts:62-74`), so an agent file's `model: "@role"` cannot select it. It is, though, the only lever over omp's own compaction request: `resolveCompactionModelCandidates` tries the session model's `compactionModel` first, then the active model, then the built-in `CHAT_MODEL_ROLE_IDS` and the largest-context model, and never consults a custom `modelRoles` entry (`omp/packages/coding-agent/src/session/session-maintenance.ts:4200-4252`). `summarize` therefore binds by setting `compactionModel` on the orchestrator's model entry to a flash sister. Summaries xMustard makes itself (the handoff and the snapshot fallback) are side calls from the extension that choose their own model; they do not go through omp's compaction path.

omp's role ids and aliases are the contract (`omp/docs/models.md:975-994`, including custom role names through `modelRoles`); a role may carry `:thinkingLevel`. Every harness role is bound explicitly, so no built-in priority list applies, and `verify` uses `slow` so the verifier differs from the worker. Per-agent step, token and time budgets are HQ-11.

### 4.2 Delegation protocol

omp supplies the transport; xMustard supplies the brief, the scope check and the result shape. The `tool_call` hook reads the `task` arguments and refuses a brief that is not prose, exceeds 400 words, embeds whole files, lacks a role, or lacks a scope for `edit`. `isolated: true` gives `edit` a separate checkout when several run (`omp/docs/tools/task.md:159-161`). The result envelope is xMustard's own: status, summary, changed paths, evidence handles, usage and needs, with the full output behind an `xm1.` handle. A child starts fresh with a packet of the ground sections its brief names, top search hits and promoted memory, and delivery is push only.

### 4.3 Scheduling and budgets

omp owns retries (`TurnRecovery`); the Go client sends one attempt on the eval path and reports the typed failure, so there is no second backoff engine. xMustard adds account and model buckets (admission uses the smaller remaining allowance; unknown limits admit at once and count) and a per-run token and request cap admitted before each model call, whose exhaustion is a terminal outcome rather than a 429. The caps are HQ-11.

### 4.4 Streaming additions

Three things beyond the inherited transport: `stream_options.include_usage` is a per-model `compat` field, not an assumption; a stream without its finish chunk is a failed outcome, never a completed one; and the Go `emit` callback returns an error that stops the reader at the first one, with a bounded buffer whose overflow is a typed failure (`omp/docs/provider-compat-reference.md:124-126`, `omp/docs/compaction.md:137-144`). No reference decides an SSE line cap, so that bound is xMustard's own.

### 4.5 The long-window context model

The `context` role exists only when a model with a window of 1M or more is declared at the endpoint. It is a librarian, not a carrier of history: it receives a capped, flattened transcript plus tools to page retained evidence, returns a checkpoint and an index of handles, and never sits in the hot loop or runs as a resident process.

### 4.6 Cost

- Every model request writes one usage row: uncached input, cached input, output, reasoning (a subset of output, never added twice), latency, first-event latency, role and model. Estimated usage carries an `estimated` flag and is excluded from cost claims.
- Prices come from models.dev; a model's config `cost` overrides the catalog row (opencode's config schema has cost only on a model, not on a provider): price decoding and override rows are `research/opencode/packages/core/src/models-dev.ts:24-67`, the config field `research/opencode/packages/schema/src/config/provider.ts:108`, and its application `research/opencode/packages/core/src/config/plugin/provider.ts:261-270`. An endpoint-reported cost beats both, and a reported zero is authoritative.
- A model with no price is `unpriced` with zero cost, t3code's `costSource` vocabulary (`providerReported | modelPriced | unpriced`, `research/t3code/packages/contracts/src/usage.ts:38`), not a silent zero. `calculateCost` in `run_control.go:1404-1422` knows four OpenAI ids and defaults everything else, so it stops being the pricing source.

## 5. Memory and context system

### 5.1 Request layout

Each role sends one byte-stable system message, then history, then a changing tail.

```
[system]  role instructions, fixed for the run; one message with fixed section markers
[history] append-only; handoff items first; the pinned recall entry sits at its fixed position
[tail]    ground packet and the current brief
```

One system message by default, the compat flag deciding whether more stay separate; nothing volatile precedes history (no clock, revision counter or recall results). Tool definitions keep a fixed order (`api-go/internal/mcpserver/tools.go`); `prompt_cache_key` is the run id, or parent run plus agent name plus ordinal for a child; `tool_choice` is never forced, and at the step cap only a final-answer instruction is appended.

### 5.2 Session-pinned projection

omp's mnemopi backend solved this: recall is a `<memories>` block on the first model turn plus a `memory_recall` entry, so resume, fork and switch resend it unchanged and the cache stays stable; staleness yields one hidden note (`omp/docs/mnemosyne-memory-backend.md:24,42,59,62`). xMustard adopts the shape with its own content and entry type, since core reserves `memory_recall`:

- The extension appends one `custom_message` with a namespaced `customType` on the first turn, as an adopted shape: `before_agent_start` results become `custom` messages and a custom message is persisted as a `custom_message` entry (`omp/packages/coding-agent/src/session/agent-session.ts:5190-5221,10656-10675`). It participates in context, and because the entry is persisted once, a sibling's write does not change its bytes; a drift note lists changed ids (`omp/docs/session.md:439-461`).
- The projection has its own byte budget with eviction by session; omp's mnemopi values (5,000 tokens, 8 recalls) are the shape, not xMustard's numbers.
- It contains human-approved memory only, because it passes `SurfaceCore`. Peer-verified facts reach other agents through the deferred index or `recall` (HQ-4).

No backend patch and no second delivery ledger is needed. omp's own `memory_recall` re-read is specific to that entry type: `findPersistedRecall` walks the current branch back to the last `reset_boundary` looking for `MEMORY_RECALL_ENTRY_TYPE` (`omp/packages/coding-agent/src/memory-backend/recall-entry.ts:112-139`). Whether an extension entry is re-read and survives a fork exactly as `memory_recall` does is verified in milestone 11 and listed under "Not verified".

### 5.3 Handoffs

A handoff moves a thread between models; every delegation and model switch writes one. Budget, selection and delivery are t3code's, inherited above: a delivery is recorded `pending`, then `injected` when the native thread accepted it or `inline` when the transcript carried it. If a delivery attempt finds its handoff already recorded `pending` for the same native thread, it fails with the uncertain-delivery error and the record stays `pending`; the native thread must be replaced before retrying (`research/t3code/apps/server/src/orchestration-v2/ContextHandoffDelivery.ts:132-141,168-174`). xMustard adds the recovery rule: omitted items are named by evidence handle, and the coverage text names an item as dropped when its evidence expired or capture failed. Strategy uses t3code's own vocabulary: `delta_context` when the target already saw the thread and `full_thread_summary` for a cold one, selected as `needsFullContext ? "full_thread_summary" : "delta_context"`; a merge-back fork uses `fork_delta_context`, where t3code does (`research/t3code/apps/server/src/orchestration-v2/CommandPolicy.ts:286`, `research/t3code/apps/server/src/orchestration-v2/Orchestrator.ts:3144,9889,10020`). Handoff records get their own count, byte cap and retention class. Handoff text is history, not instructions; reasoning content is never replayed into another model.

### 5.4 Compaction

Compaction is omp's; the harness only sets the order, reserve, threshold and `keepRecentTokens` (`omp/docs/compaction.md:542-546`). xMustard's deterministic 2 KB snapshot (`integrations/pi/src/compaction.ts`) is offered through `session_before_compact` and replaces a pass only when its recovery promise holds. Registering that hook has a named cost: omp skips async (speculative) compaction while an extension registers it (`omp/docs/compaction.md:543`), and the `compact` cache-warming strategy never runs with `session_before_compact` handlers (`omp/docs/settings.md:1213`). The `context` role is selected by its agent file's `model: "@role"` naming a custom `modelRoles` entry (`omp/docs/models.md:975-994`, `omp/docs/task-agent-discovery.md:44`); omp's compaction request never consults that entry (section 4.1). A checkpoint is ephemeral: its durable facts go to `remember` as candidates and are verified where the orchestrator already reads the child result.

### 5.5 Cache-aware pruning

omp prunes old tool output first with the inherited policy. xMustard adds only its own recovery handles: a pruned xMustard result keeps an `xm1.` handle, and supersede keys are deterministic because the nine tools know their own arguments (`search(query, index revision)`, `explain(path)`, `impact(arguments, HEAD)`).

### 5.6 Memory events

Memory is never pushed into a running stream. At each step boundary the harness reads the ledger after the last sequence it saw and delivers bounded notices (`memory.proposed`, `memory.verified`, `memory.invalidated`, `handoff.ready`, `child.completed`, `context.tokens`). A notice names an entry id; its text is fetched by `recall` and injection-scanned on delivery, so an unverified proposal never reaches another agent's context automatically.

### 5.7 Verification across agents

Run-scoped memory works only when the harness's principals are listed in `trusted_run_key_principals`, which unset trusts nobody (`memory_scopes.go:243`); open mode treats every caller as one identity, so multi-agent runs require auth (HQ-3). The author of an entry does not count as its verifier above threshold 1 (`memory_verify.go:409-417`), and the verifier must be a distinct owner, not only a distinct principal id (`memory_provenance.go`, `checkOwnerDistinct`).

### 5.8 Measuring the context system

Four numbers, each with a committed baseline:

- **A. Tokens per solved task.** Uncached and cached input, output, requests and compactions by role, across the existing arms (`memory_off`, `ungoverned`, `governed_no_drift`, `governed_drift`) with a paired test; governed must not be worse than `memory_off` by 10 points of solved rate at 95% confidence.
- **B. Recall quality.** A memory-recall gate beside `scripts/bench/retrieval_gate.py`: 200 memories, 40 paraphrased queries with gold ids, recall@5 and MRR, model-free.
- **C. Cache efficiency.** Hit rate from reported usage only, plus a warm-to-cold invalidation counter naming the property that changed.
- **D. Corpus.** A `context` task class with at least 20 tasks, including a planted wrong-but-plausible memory as a control.

These compare xMustard against its own ablations; a competitor claim needs a separate, dated, first-party measurement (`AGENTS.md`).

## 6. CLI and UX

The harness uses omp's interaction model and configures it; it adds no second one.

- **Modes.** omp's session modes are plan, goal, loop and vibe (`omp/packages/coding-agent/src/modes/interactive-mode.ts:828-834`); there is no plan/build/ask triad. Plan mode is read-only (`omp/docs/cli-reference.md:138`), toggles with Alt+Shift+P (`app.plan.toggle`, `omp/docs/keybindings.md:39`), and restricts subagents to read, grep, glob and web_search (`omp/docs/task-agent-discovery.md:398-405`). Mode changes go through `ctx.sessionModes.set`, interactive TUI only (`omp/docs/extensions.md:452`).
- **Side question, title, recap.** `/btw` answers on the session's model and never enters the transcript (`omp/docs/slash-command-internals.md:295-320`); injection is off unless `btw.inject` is set (`omp/docs/settings.md:1099`). The first title is a fork of the first reply with the tiny model as fallback, disabled by `--no-title` or `PI_NO_TITLE` (`omp/docs/config-usage.md:303-307`, `omp/docs/cli-reference.md:94`). The idle recap is on after 240 s and journaled, never placed in the transcript or context (`omp/packages/coding-agent/src/modes/settings.ts:1772-1801`).
- **Chrome.** `statusLine.contextLine` defaults to `embedded` with ticks at both compaction boundaries (`omp/packages/coding-agent/src/modes/settings.ts:231-260`); themes are omp's JSON palettes, defaults `titanium` and `light`, hot-reloaded (`omp/docs/theme.md:226-231`). The harness ships none of its own.
- **Headless and keys.** Print, JSON and RPC share `createAgentSession`, and RPC writes a ready frame before commands (`omp/docs/rpc.md:32-55`); `keybindings.yml` and `app.*` actions are the key vocabulary (`omp/docs/keybindings.md:9-13`). The extension loads with `--trusted-extension`, though project hooks are still discovered (section 3.4).

## 7. Ecosystem compatibility

### 7.1 opencode v2

`research/opencode` is 2.4.5; "v2" names the architecture, and its protocol is experimental in its own source. Four tiers, cheapest first:

| Tier | What xMustard provides | Cost |
|---|---|---|
| A. Provider | The endpoint already speaks OpenAI chat completions with SSE, `finish_reason` and `usage`. | None |
| B. MCP server | `http://127.0.0.1:8042/mcp`, which exists; the nine tools tolerate sequential scripted calls. | None |
| C. Plugin | `integrations/opencode` registers tools, injects memory at `context`, routes compaction and title through `experimental.model.resolve`, and supplies summaries at `compaction`. | One milestone |
| D. Server protocol | About 35 hand-maintained groups against a generated client. | Out |

The plugin pins `@opencode/plugin` 2.0.1 and follows opencode's discovery for config roots, agents and skills (`research/opencode/packages/core/src/config/discovery.ts:88-107`). The two 2.x versions do not share their hook set: 2.0.1's `SessionHooks` carries `prompt`, `context`, `compaction`, `generate`, `title`, `model.request`, `http.request`, `http.response` and `retry`, and `experimental.model.resolve` is not there. Which release first added the hook is not settled here: the v2.2.7 notes list "GitHub Copilot Auto: Pick Auto in the model picker …" with #62997 (`research/opencode/CHANGELOG.md:796-800`) and do not name the hook, so linking it to that release is an inference, and the earlier tarball comparison was not recorded in a reproducible way. What the checkouts show is that it is absent from 2.0.1's `SessionHooks` and present in the 2.4.5 checkout at `research/opencode/packages/plugin/src/effect/session.ts:209-224`. Tier C's compaction and title routing needs that hook, so the pin moves to 2.4.5 — the version `research/opencode` checks out — and milestone 20 records the bump. Experimental routes carry no guarantee, so it degrades when they are absent.

### 7.2 MCP

MCP clients connect through `rust-core/src/bin/xmustard-relay.rs` or `/mcp`, keeping one connection per session. Long `tools/call` responses send a comment heartbeat; the streamed handler has no write deadline, since `WriteTimeout: 300s` (`api-go/cmd/xmustard-api/main.go:133`) would otherwise cut a stream at five minutes; `ground` answers 503 with `Retry-After` until the store is ready. When the harness consumes MCP servers itself it uses omp's client, inherited above.

### 7.3 Worker CLIs

Worker CLIs follow t3code's provider adapters. That is a transport to another agent, not a model wire format, so it does not touch the OpenAI-compatible rule for xMustard's own calls.

| Worker | How it is driven | Limit |
|---|---|---|
| Codex | App-server JSON-RPC on stdio with 2-minute request deadlines (`research/t3code/apps/server/src/orchestration-v2/Adapters/CodexAdapterV2.ts:102-104,643-655`). No Responses facade. | One concurrent run |
| Claude Code | In-process through `@anthropic-ai/claude-agent-sdk` (`research/t3code/apps/server/src/orchestration-v2/Adapters/ClaudeAdapterV2.ts:54-75`). | Its own subscription; off by default |
| Gemini / Antigravity | ACP through an `effect-acp` client, v2 preview negotiating down to v1 (`research/t3code/docs/user/providers-acp.md:5`). | Only if the owner asks (HQ-2) |
| OpenCode, Grok, Pi | Managed HTTP server or external URL; the bundled Cursor SDK; upstream Pi 0.87.1 with the current extension. | One concurrent run each |

Workers are opt-in, capped at one concurrent run each, and excluded from the 50 to 100 MB line while they run; the docs say so.

## 8. Agentic data pipeline

### 8.1 Privacy boundary first

- **The sink does not exist without a grant.** The daemon creates it only for a run the owner starts with explicit training intent, per run, and only for a repository granted in `sources.yml`; an unset store directory means no capture and no cost.
- **User sessions are never a source.** `POST /api/workspaces/{ws}/agent/query` and the hook routes have no path to the store.
- **No network, nothing leaves the machine.** The dataset packages import no `net`, a test checks the binary's dependency closure, and export is a local write.
- **Outside the data directory.** The store refuses a path inside `XMUSTARD_DATA_DIR`, so a store backup never contains training data.

### 8.2 Sources

| Class | Source | Grant |
|---|---|---|
| `eval_parity` | `xmustard-eval` over `eval/tasks/parity/corpus.yaml` | Corpus `license` on the allowlist, or a recorded owner decision |
| `synthetic` | Tasks the orchestrator drafts and `validate` accepts, including the `seed.yaml` fixtures | One recorded `grant: owner` |
| `owner_repo` | Harness runs on a granted repository | `xmustard-dataset grant`, with a presence token |
| `oss_permissive` | Pinned clones used as task substrates | Allowlisted licence at a pinned commit |
| `contributed` | Reserved | Not built; needs a per-session opt-in |

The allowlist is MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC, 0BSD, Unlicense and CC0-1.0; anything else needs a per-repository decision.

### 8.3 Sanitizing pipeline

Each stage records its version and counts. A refusal discards the whole record; records are dropped, never truncated.

1. **Grant check** before any content is read.
2. **Secret-path refusal** with `redact.IsSecretPath` (`api-go/internal/redact/secretpath.go`).
3. **Secret redaction** with the production redactor, including environment values (`api-go/cmd/xmustard-ops/capture_fixture.go:63`).
4. **Typed placeholders** for home, work root, run marker and host, keyed per export so coreference holds.
5. **Size caps.** A tool result over 128 KiB is elided; messages and steps are separate capped objects, and the ledger record holds hashes and counts. A flat 8 MiB cap would discard the long trajectories the product is for.
6. **Verification pass** over the canonical bytes; any finding refuses the record.
7. **Injection labels**, excluding flagged records from SFT targets unless `--include-adversarial`.

`docs/SECURITY.md` states that redaction is pattern-based (`docs/SECURITY.md:874`). The 8-2048 byte `SecretEnv` range is in the code: values shorter than 8 or longer than 2048 bytes are skipped (`api-go/internal/redact/redact.go:288-290`). A record whose verification finds a provider key of any length is refused.

### 8.4 Storage and record

Content-addressed objects under 0700 with 0600 ledger and key and 0400 objects; every path component is checked for symlinks. The ledger is hash-chained, so a deleted revocation tombstone breaks the tip; `prune` is the only delete path. The store has a retention policy, a byte quota, `xmustard-ops dataset backup` and `check`, HMAC digests (no offline secret confirmation), and an absolute private output directory for exports.

A record holds run metadata (ids, role, model as served, harness build), task metadata (prompt, class, repository id, commit, licence), the run's messages, one step per model request with usage and latency, the delegation tree, outcomes and labels (memory votes only as role plus "distinct from author"), and the sanitize report. Provider reasoning text is not stored; only its token count.

### 8.5 Export

`xmustard-dataset export --format sft|rl|dpo` builds from a named head hash.

SFT is JSONL in OpenAI chat shape with a train-on mask over assistant turns; RL is one row per attempt with a reward, fixtures excluded because their environment is not reproducible; DPO pairs come from the eval's arms when they disagree. Exports are deterministic (same head and spec, identical bytes), ordered by record hash then sequence, and taint is computed into the manifest so an export never mutates the ledger.

### 8.6 Agents and the store

Managed runs get a scrubbed environment. Today `runManagedProcess` calls `exec.Command` without setting `Env` (`run_control.go:538`), so an agent inherits the daemon's variables, including auth tokens; this design closes that. Spooled artifacts go through the redactor, 0600 inside 0700. `grant`, `revoke` and `prune` require a typed presence token, as `review approve` does. A cancelled run still produces a record with outcome `cancelled`, because capture attaches to the terminal transition.

## 9. Security model

### 9.1 Network and egress

- The API binds loopback by default; `XMUSTARD_API_HOST` can change that, so startup fails when relay or streaming routes are enabled on a non-loopback bind without auth and TLS, and a relay route serves only with auth and a run credential.
- omp can export OTLP telemetry only when `telemetry.otlpExportEnabled` is set and an OTEL endpoint exists (`omp/docs/environment-variables.md:751-753`); the harness profile leaves it off, and the consent-gated Auto-QA push stays off (`omp/packages/coding-agent/src/tools/report-tool-issue.ts:8-31`). A deny test fails if the harness process opens a non-loopback connection the owner did not configure.
- Endpoint detection is GET-only, cached and offline-configurable (`omp/docs/models.md:225-234`); the profile pins the endpoint and disables discovery. Model requests are redacted before leaving the process, each provider is classified local or hosted, and a hosted sister receiving workspace source is an owner decision (HQ-6). Each request records a prefix digest.

### 9.2 Injection surfaces

`Decide` (`api-go/internal/injection/policy.go:117-136`) admits pulled surfaces unconditionally and checks only pushed ones; a ground packet or recall at a turn boundary is pushed. Two surfaces are added at `policy.go:76-82`:

| Surface | `push` | `minBasis` |
|---|---|---|
| `harness` (ground packet, injected recall) | true | `BasisSelfAsserted` |
| `handoff` (derived, unverified history) | true | `BasisUnverified` |

A flagged candidate is withheld, not truncated. The extension is the only writer of memory or handoff text into the prompt, and a test asserts no path writes prompt text without `Decide`.

### 9.3 Approval and identity

- **Approval mode.** omp's four modes, `yolo` default and `tools.restrictedFolders` are inherited. The one approval deviation is the merge deny. The primary lever is `tools.approval.bash: deny` supplied by a `--config` overlay or a runtime override, which outrank project config (`omp/docs/settings.md:124-136`); a `tools.approval` record in the global config is not enough, because project config deep-merges over it and can set `bash: allow` (`omp/docs/settings.md:295-329`). omp honours `tools.approval` in every mode and a user `deny` always denies (`omp/docs/approval-mode.md:72-98`). If bash must stay available, the deny becomes anchored, case-sensitive `bash.patterns` rules for the enumerable command shapes (`*` is the glob's only wildcard and wrappers such as `env git push` are not unwrapped, so the rules are not containment; `omp/docs/settings.md:196,217`). A starting set, non-exhaustive because `deny` rules are also checked per tokenized segment (`omp/docs/settings.md:244`): `git push*`, `git * push*`, `git merge*`, `git * merge*`, `git * --force*`, `git * -f*`, and the `gh`/`git` branch-protection shapes the profile needs. It is paired with a `tools.approval.eval: deny` (a `bash.patterns` rule does not apply to the same command run through `eval`), plus a `tool_call` refusal as the backstop (`omp/docs/approval-mode.md:112,115-121`). Whether the overlay-supplied deny is honoured under a project `yolo` in the pinned profile is under "Not verified".
- **Children and open mode.** Every child agent file lists its tools and excludes `bash` and `write` except for `edit`, whose apply goes through the hardened diff policy (`api-go/internal/gitdiff/gitdiff.go`). Open mode gives one identity every role, so multi-agent runs refuse to start in it.
- **Principals.** Minting is admin-only (`api-go/cmd/xmustard-api/route_gates.go:73`); the operator creates one credential per role through `xmustard-ops`, and the orchestrator's owner is the operator's token. Distinctness is by principal id and, when enabled, by owner; synthetic principals never count toward a quorum. Per-run credentials live in memory as short-lived HMACs, refreshed on activity and never appended to the token file.

### 9.4 At rest

- `runRecord.Prompt` and output paths are stored today with no retention class (`api-go/internal/govstore/retention.go`); this design adds a class and an erasure rule.
- API keys are referenced by environment variable name, or held in omp's credential store, never in a project file (`omp/docs/providers.md:33-43`). A relay refuses any header value containing CR or LF, not only the token.

## 10. Reliability, budgets and testing

### 10.1 Outcomes and reconciliation

Outcome sets, the startup reconciliation shape and the resend bound are t3code's, inherited above. xMustard's own **failure set** is `rate_limit`, `overloaded`, `context_overflow`, `payload_too_large`, `invalid_request`, `auth`, `content_filter`, `provider`, `timeout`, `network`, `protocol`, `process_exited`, with one retry-table row per class and an exhaustiveness test. xMustard's recovery table:

| Found at startup | Action |
|---|---|
| Run `running` | `cancelled`; a system notice carries t3code's restart detail |
| Child run `running` | `cancelled`; the parent gets one status message |
| Recovery armed, reset in the future | Kept |
| Recovery armed, reset in the past | `interrupted` |
| Handoff `pending` after an attempt | Delivery fails with the uncertain-delivery error and the record stays `pending`; the native thread must be replaced before retrying |
| Pending run-plan approval | Expired with reason `restart` |

A clean shutdown is a separate path: xMustard's `ShutdownInFlight` already marks each live run `interrupted` before signalling it (`api-go/internal/workspaceops/shutdown.go:55-63`), and `interrupted` is a terminal status in the store (`api-go/internal/workspaceops/run_control.go:159-166`). This design keeps that existing shutdown record rather than rewriting it to t3code's `cancelled`; a run still `running` at startup was left by an unclean exit and follows t3code's `cancelled` rule above. The "recovery armed" rows and the `interrupted` outcome for a reset already in the past are xMustard's own; t3code's usage-limit worker declines to arm such a reset instead of writing a run status (`research/t3code/apps/server/src/orchestration-v2/UsageLimitRecoveryWorker.ts:34-45`). Resends repeat only the model call after the last committed assistant turn; a persisted tool result is never re-executed, and retry bounds persist per step so a restart cannot reset them. Cancellation must reach provider calls: today `OpenAIChat` builds its own context from `context.Background()` (`openai_providers.go:453`), so a run-scoped cancel function is registered by run id. The kill ladder is SIGTERM to the group, a 5 s wait, then SIGKILL (`api-go/internal/rustcore/kill_unix.go:31` sends SIGKILL at once today); the relay gets a read deadline per request, a response byte cap and `-32603` when a stream ends without a response.

### 10.2 Budgets

| Budget | Line | Measured by |
|---|---|---|
| xMustard-owned tree | Summed PSS at or below 100,000,000 bytes, unchanged | `make bench-gate` |
| omp process | Measured first, then p50 plus 15% | New entry in `scripts/bench/budget_ledger.json` |
| Soak slope over 2,000 turns | At most 4 KiB per turn from turn 200 to 1,900 | `scripts/bench/harness_soak.py` on the Linux build machine |
| Return to baseline | Within 8 MiB after disposal and collection | Same run |
| Time to ready | p50 3 s, p99 6 s | Startup gate |
| Harness overhead before a request | p50 150 ms, p99 400 ms | Against the fake server |
| Tokens per solved task | Median uncached prompt tokens within 5% of the frozen base | Token gate |

The slope bound is the gate and the 8 MiB bound catches a step change; collection goes through a test-only hook. External agent roots count as outside the xMustard tree (`scripts/bench/rss_bench_v2.py`), so omp gets its own absolute ceiling and subagent workers count there. The usage ledger uses its own WAL database. Tripwire: if omp's steady PSS on Linux exceeds 400 MiB with the native addon loaded, a pure Go harness is reopened.

### 10.3 Testing

- **Fake OpenAI server.** Scripts text, reasoning, a tool delta split inside a multi-byte character, a usage-only final chunk, 429 in both Retry-After forms, 402/413/401/502, a cut inside an event, `finish_reason: length`, an omitted finish reason, and crash holds.
- **Provider doubles.** omp's `createMockModel` drives the agent without HTTP (`omp/packages/ai/src/providers/mock.ts:1-43`); opencode's recorder refuses a cassette containing a secret rather than redacting it (`research/opencode/packages/http-recorder/src/redaction/secrets.ts:3-21`), and about 30 recorded exchanges per family replay on every pull request; t3code's replay fixtures run through the real adapter and projections with a completeness check (`research/t3code/apps/server/src/orchestration-v2/testkit/ProviderReplayFixtures.ts:26-48`).
- **Extension under omp.** Ground once, recall once and replayed after fork, a handle for every masked item, an unknown agent blocked at spawn.
- **Edge registry.** The t3 lessons matrix becomes `eval/edge/matrix.json`; a guard test fails on a row without a test.
- **Race and clock.** Nightly `go test -race -count=3`; the date-pinned tests are fixed first (`docs/research/T3CODE_LESSONS_2026-12-07.md:65`).
- **Test rules and CI.** t3code's rules, inherited above. A terminal aggregate job, a nightly soak and a macOS job; nightly jobs run on the Linux build machine through a scheduled SSH run that uploads its report, and no persistent runner on a development machine (HQ-7).

## 11. Build plan

One mergeable pull request per milestone. S is under a week, M one to two weeks, L more. Ids stay stable; the note at the end says what changed.

| # | Milestone | Contents | Depends on | Acceptance check | Size |
|---|---|---|---|---|---|
| 0 | Clock guard and CI aggregate | Fix date-pinned tests; date guard; terminal `check-summary` job | None | A literal date inside the horizon fails the guard; a cancelled job fails the workflow | S |
| 1 | Fake server and SSE client | `openaifake`; `modelrelay` reader with a bounded buffer, cut detection and usage parsing | 0 | Cassettes replay with no network; a cut before the finish chunk is never `completed` | M |
| 2 | Failure set, outcomes, ledger | Closed failure classes with one retry-table row each; inherited outcome vocabulary; usage migration | 1 | Exhaustiveness test; one row per request with `estimated` flagged | M |
| 3 | Conformance record | Record the endpoint's streaming, usage block, token field, 429 headers and multi-system support | 1 | Each capability is `yes`, `no` or `unknown`; unknown uses the data path | S |
| 4 | Go tool-calling run | Minimal loop over `modelrelay` with run-scoped cancel, budget and lineage fields; no retries | 2, 3 | a cancel closes the connection within one chunk; a scripted multi-tool task completes | M |
| 5 | Shared extension core | `integrations/shared/` extracted from `integrations/pi/src` | 0 | `cd integrations/pi && npm run check` passes unchanged | M |
| 6 | omp host and profile | `integrations/omp/`: tools, projection, masking via `context`, snapshot compaction, `--trusted-extension`, user-layer config | 5 | Host contract test loads under pinned omp; a masked result survives replay and fork | M |
| 7 | Operator profile and merge gate | `--trusted-extension` launch, `mcp.enableProjectConfig: false`, `tools.approval.bash: deny` from a `--config` overlay (or the anchored `bash.patterns` deny, `tools.approval.eval: deny` and `tool_call` refusal if bash stays available), scrubbed child environment | 6 | The overlay deny holds while a project config sets `bash: allow`; a child cannot read auth tokens | S |
| 8 | Retired | Memory-backend patch dropped; folded into 6 and 11 | — | — | — |
| 9 | Roles and delegation | `modelRoles` and agent files, `tool_call` brief and scope gate, spawn allowlist, isolation for `edit` | 4, 6 | A spawn without a role is refused; overlapping `edit` siblings are isolated | M |
| 10 | Usage from omp | Extension sends one record per request; omp stays the only retry owner; `providers.cacheWarming: off` | 2, 6 | One row per request; no warming request while `cacheWarming` is off | S |
| 11 | Session-pinned projection | First-turn `custom_message`, drift note, byte budget | 2, 6 | After a sibling's `remember`, the prefix digest is unchanged and one note lists the id | M |
| 12 | Handoffs | Handoff table, t3code budget and selection, `pending`/`injected`/`inline` delivery and retention | 4 | Exact-equality budget tests including two images; a pre-consumption refusal retried; delivering a handoff whose record is already `pending` against the same native thread fails with the uncertain-delivery error and the record stays `pending` | L |
| 13 | Compaction | Configure omp's order and thresholds; snapshot replacement via `session_before_compact` | 9, 11, 12 | A worker at 90% of its window compacts with the configured order; the compaction request is served by the model set as `compactionModel`; the token gate reports | M |
| 14 | Harness event endpoint | xMustard's replay-after-cursor SSE with bounded subscribers; omp's RPC covers headless runs | 2 | A fast producer fails the stream instead of growing; a stream outlives 300 s | S |
| 15 | Readiness and relay | Startup gate at 503, t3code's recovery cells, kill ladder, relay deadline and heartbeat | 2, 4 | Every recovery cell passes; a cut stream yields `-32603`; an early request is refused | M |
| 16 | Injection surfaces | `harness` and `handoff` surfaces; single-writer test | 6 | A flagged handoff item is withheld; no path writes prompt text without `Decide` | S |
| 17 | omp UX profile | Mode bindings, keybindings, title and recap, context meter, theme | 6, 9 | Key-binding table test; `/btw` leaves the transcript unchanged | S |
| 18 | Dataset store and sanitizer | `agentdata/{record,store,sanitize,license}`; licence field on the corpus | 0 | Round-trip and tamper tests; the network guard over the dependency closure; `validate` refuses an unlicensed task | L |
| 19 | Export and capture sink | Presence-gated `grant`, `revoke`, `prune`; SFT/RL/DPO export; the sink for owner-started runs | 4, 18 | Two builds byte-identical; unset store writes nothing; a planted `.env` leaves no byte | L |
| 20 | opencode plugin | Server entry, `context` hook, light-model routing, version pin bumped to `@opencode/plugin` 2.4.5 for `experimental.model.resolve` | 11 | Loads against 2.4.5; a compaction request resolves to the light model | M |
| 21 | Worker CLIs | t3code adapter interface and version policy; adapters per HQ-5 | 4, 15 | An unrated version refuses with a named action; Codex runs with no facade; one recorded transcript replays | M |
| 22 | Footprint and soak | omp scenario with an absolute ceiling, a 9-subagent run that starts a worker, slope gate, ledger entries | 6, 9 | Numbers published for omp idle, loaded and after soak on the Linux machine | M |
| 23 | Context benchmarks | Token-cost metrics, recall gate, `context` task class, `make bench-context` | 4, 13 | All four numbers reported with a baseline file | M |

Milestones 18 and 19 do not depend on the omp work and run in parallel with 5 to 17.

**What changed.** 8 is retired (no backend registration; folded into 6 and 11); 7 shrank to an operator profile and merge deny; 13 shrank to configuring omp's order plus the snapshot replacement; 17 shrank to an omp profile; 20 moves the `@opencode/plugin` pin to 2.4.5 for `experimental.model.resolve`; 21 lost the Responses facade; 2 and 10 changed only in what they inherit.

## 12. Open questions for the owner

**Settled by reference, or by the owner**

| Id | Question | Answer | Source |
|---|---|---|---|
| HQ-1 | Is a Bun runtime in the tree acceptable? | Yes; omp as the base implies it. The 400 MiB tripwire is a note under 10.2. | The owner's 2026-12-07 request names oh-my-pi as the base, and omp runs on Bun; no separate written answer |
| HQ-8 | Is a specific long-window model required? | No; any long-window OpenAI-compatible model, off until declared. | The owner, in the 2026-12-07 conversation: the 4M-token model named was "a suggestion" |
| HQ-10 | What is the model provider key's source? | omp's seven-step precedence: runtime override, `models.yml` key, stored OAuth, stored API key, extension fallback, environment variable, other stored key. | `omp/docs/providers.md:33-43` |
| HQ-12 | Does the endpoint return `usage` in streams and honour `Retry-After`? | The compat layer and `TurnRecovery` handle both; each capability is recorded yes, no or unknown, never assumed. | `omp/docs/provider-compat-reference.md:21-32,124-126`, `omp/docs/non-compaction-retry-policy.md:134-138` |
| HQ-13 | Is prompt-cache warming allowed? | omp's `idle` default warms between runs only while the avoided miss beats the refresh by $0.05, stops under 10 s, and keeps warming at a 15% continuation probability until 30 minutes after the last real request, so it covers only cache lifetimes shorter than that window. The harness sets `providers.cacheWarming: off` for now (a deviation: warmers are model calls that cost money and leave the machine, see 9.1) and milestone 10 asserts no warming request. | `omp/packages/coding-agent/src/session/settings.ts:1403-1428`, `omp/docs/settings.md:1212,1230` |
| HQ-14 | Should recap after every turn be on? | omp's idle recap is on after 240 s and journaled, never in the prompt or transcript. | `omp/packages/coding-agent/src/modes/settings.ts:1772-1801` |

**Open owner questions** (no reference can answer these)

| Id | Question | Options | Recommended default |
|---|---|---|---|
| HQ-2 | Is Gemini required, and how? | A. Only over OpenAI-compatible chat. B. The Antigravity ACP adapter. C. A native Gemini client. | A. B adds a second subscription path; C breaks the OpenAI-compatible rule. |
| HQ-3 | One credential per agent role, or one shared token? | A. One per role, by the operator. B. One shared token. | A. With B no sister can verify another's memory and the multi-agent promise fails. |
| HQ-4 | May the pinned projection carry peer-verified memory? | A. Human-approved only. B. Also peer-verified. | A. B would let a run's own unreviewed facts reach every agent. |
| HQ-5 | Which worker CLIs ship in v1? (The Responses-facade half is settled: t3code drives Codex over app-server JSON-RPC, so no facade.) | Any subset of Codex, Claude Code, Gemini/ACP, OpenCode, Grok, Pi. | The adapter interface plus Codex, the one worker with a verified path; others follow by config. |
| HQ-6 | May hosted sister models receive workspace source and tool output? | A. Yes, after redaction and per-provider local/hosted classification. B. Local only. | A, with redaction on and a log of what left. |
| HQ-7 | How does the build machine join CI? | A. Scheduled SSH run uploading a report. B. Persistent self-hosted runner. | A. B puts repository credentials on a development machine. |
| HQ-9 | Which models make up the lineup, and what are their prices? | The request names Kimi, GLM 5.4 or M4 as orchestrator and MiniMax M3.1, GLM 5.3 Flash, DeepSeek 4.1 Flash as sisters; ids and prices are unconfirmed. | The owner supplies ids and assigns each sister to its own `modelRoles` entry (section 4.1); prices come from models.dev with per-model config overrides, and cost is `unpriced` until a price exists. |
| HQ-11 | Which token and request caps apply per run and per role? | A fixed table, or learned from observed 429s. | A fixed table, learned limits only tightening it, and a hard stop as a terminal outcome. omp's depth and concurrency are inherited, not tunable here. |
| HQ-15 | Is trajectory capture in scope now, and on what terms? | A. First-party runs only. B. Deferred. | A, on an encrypted volume, presence-gated grants, injection-bearing records excluded from SFT. |
| HQ-16 | Which licences are allowed for task substrates? | The nine in section 8.2, or another list. | The nine; anything else needs a decision per repository. |
| HQ-17 | What happens to stored prompts? | Keep, a retention class with erasure, or never store. | A retention class with erasure; no prompt text beyond the run's life unless capture is granted. |
| HQ-18 | Is Windows in scope? | Yes or no. | No, until Windows CI exists. |

## 13. Review notes

**This revision (2026-12-07).** The owner asked for a design based on t3code, opencode and oh-my-pi, which already carry the decisions. The draft's own choices were replaced: omp's compaction order and thresholds, `TurnRecovery`, watchdogs and extension hooks; opencode's config roots, permission rules, small-model order and models.dev pricing; t3code's provider adapters, handoff budget and delivery, readiness, reconciliation and outcome sets. The custom six-method compaction chain, retry and backoff numbers, 120 s watchdogs, plan/build/ask triad, custom theme and `/v1/responses` facade were removed because an inherited decision replaces them. No omp patch is carried: memory uses extension injection, and trust uses `--trusted-extension`, `mcp.enableProjectConfig: false` and the operator layer. Six questions are now settled by reference or by the owner; twelve remain.

**Findings applied (2026-12-07 review).** Startup reconciliation now writes t3code's `cancelled` for a run left `running`, with the restart detail, instead of inventing `interrupted`; xMustard's own `interrupted` remains only for the existing clean-shutdown record and the stale usage-limit reset, and that distinction is stated in 10.1. Handoff delivery is `pending`/`injected`/`inline` with an uncertain-delivery error on a duplicate `pending`, not a persisted `uncertain` status; 10.1 and milestone 12 were reworded. The merge deny names `tools.approval.bash: deny` from a `--config` overlay or runtime override as the primary lever, with the anchored-glob constraint and `tools.approval.eval: deny` if bash stays available, and the project-precedence question moved to "Not verified". Cache warming is set `off` as a deviation, since inheriting `idle` and asserting zero warmers contradicted each other; HQ-13 now carries the 30-minute window and the $0.05 floor. `compactionModel` is recorded as a per-model `models.yml` option, not a selectable role. 5.2 now says the extension `custom_message` shape is adopted and its re-read/fork behaviour is verified in milestone 11. The `SecretEnv` byte range is cited to `api-go/internal/redact/redact.go:288-290` and the pattern-based limit to `docs/SECURITY.md:874`.

**Findings applied (2026-12-07, third review).** `summarize` now binds through `compactionModel` on the orchestrator's model entry, because omp's compaction candidates are the session model's `compactionModel`, the active model, the built-in `CHAT_MODEL_ROLE_IDS` and the largest-context model, and never a custom `modelRoles` entry; milestone 13 checks which model served the request. The role-fallback row states the full chain (`memory` → `tiny` → `smol`). The `experimental.model.resolve` history no longer quotes words the changelog does not contain: the first release carrying the hook is an inference, and only its absence in 2.0.1 and presence in 2.4.5 are stated. Grok is cited to t3code's `cursor` driver; the wire-format constraint is attributed to the owner request, not `docs/VISION.md`; the `unpriced` vocabulary cites `usage.ts:38`; HQ-1 and HQ-8 name what in the owner's request settles them.

**Applied, by theme (first draft)**

- **Base and trust.** Project hooks and settings are omp's; the harness limits discovery with `--trusted-extension`, a pinned profile and project MCP off. Cache warming is set to `off` as a deviation from omp's `idle` default (HQ-13), and the footprint line includes subagent workers.
- **Orchestration.** `before_subagent_spawn` sees the agent, not the brief, so the brief gate sits in `tool_call`. Open mode would let plan approve and run accept pass for an agent and make the relay unauthenticated paid egress; per-run tokens in the token file slow every auth lookup; buckets are per account and per model.
- **Memory, data and reliability.** No streaming client or tool loop exists today (`openai_providers.go:448` sends `stream: false`; `provider_run.go:114` makes one call), so the loop is milestone 4. Handoff history was labelled as passing `Decide` when the recall surface admits everything. Provider calls are detached from cancellation, streaming bypasses byte admission, resends never re-execute tools, streamed handlers outlive the 300 s write timeout, and the usage ledger does not write to the governance store.

**Rejected, with the reason**

- *"Run the agent loop in Go and use omp only as the front end"*. The owner asked for oh-my-pi as the base; Go keeps only a minimal loop (milestone 4).
- *"A 300 s first-event timeout is the omp default"* and *"900 s is the floor for some models only"*. `idle-iterator.ts:5-6` sets both defaults to 900,000 ms while `provider-streaming-internals.md:265` says 300,000 ms; the code wins and the draft's 120 s override is gone.
- *"SQLite newer than 3.39.4 must be avoided"*. The store uses the bundled pure-Go driver (`api-go/internal/govstore/store.go:53-55`).
- *"Add a `wait` tool and a tenth MCP tool for spawn"*. The spawn surface is omp's `task` tool plus the `tool_call` gate.
- *"The word joiner prevents slash commands in history from running"*. omp runs slash commands from input; the real risk is a model following handoff instructions, which the `handoff` surface addresses.
- *"The relay retries up to five times"*, *"recording real exchanges is user-data capture"*, *"cache keep-alive, priced and opt-in"*, *"do not use snapcompact"*, *"order handoff first"*. Superseded: omp owns retries, cassettes come only from the eval corpus through the redactor with no user session (HQ-17), and omp's compaction order is inherited; warming is the one place the harness deviates, setting `off` for cost (HQ-13).
- *"The four-agent scale scenario peaked at 190 to 232 MiB"*. The number is not in `docs/` or `scripts/bench/budget_ledger.json`.

**Not verified**

- Whether project agent markdown and skills still contribute prompts with `--trusted-extension` and project MCP off; the README states the risk until tested.
- Whether an extension-written `custom_message` survives a fork exactly as `memory_recall` does (milestone 11).
- Whether `tool_call` can block a `task` with the full brief in every omp mode (milestone 9).
- Whether the overlay-supplied `tools.approval.bash: deny` (or, if bash stays available, the anchored `bash.patterns` deny) is enforced under a project `yolo` in the pinned profile (milestone 7). omp documents that a user `deny` always denies (`omp/docs/approval-mode.md:72-98`), so this is a test to run, not a design risk.
- Whether omp's RPC modes cover the headless path, and whether the Pi extension loads under omp (milestone 6).
- Any memory, latency or cost figure. The t3code handoff numbers were checked against `handoffBudget.ts`; the rest of its handoff service was not re-read.
