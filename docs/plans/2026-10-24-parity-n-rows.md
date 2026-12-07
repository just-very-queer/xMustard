# WS-N row specifications — 2026-10-24

Scope: specifications for every WS-N1–N34 proposal in the two 2026-10-03 research reports. Status below is based on this worktree’s current source, not on a branch name or historical claim. “Implemented” means the proposed contract is present; related machinery alone is not completion. The nine MCP tools remain the public tool set; deepen `search`, `impact`, `recall`, `remember`, `verify` and existing service/CLI surfaces rather than adding a tool (repository `AGENTS.md`, “What This Repo Is For”).

**Owner decisions (2026-12-06).** The owner accepted the plan default for every open question below (OQ-N1..OQ-N34), and for each row's **OWNER DECISION** compatibility marker the recommended default, which is the same answer. Each OQ bullet in "Owner decisions" carries the decision in place; nothing in these specifications waits on the owner any more.

Shared gate vocabulary: **Go gate** = `cd api-go && go vet ./... && go test -count=1 ./...`; **Rust gate** = `cd rust-core && cargo test && cargo clippy --all-targets`; **retrieval gate** = `make bench-retrieval`; **budget gate** = `make bench-gate`. For docs-only rows, acceptance is content/review validation, not a code test. The existing process-tree target is approximately 50–100 MB; no row below claims new measurements. `bench-gate` is owed whenever persistent allocations, resident processes, or process count can change; otherwise document why not.

## Engine — report 2026-10-03 §3.1

### WS-N1 — Byte-exact output accounting (S, Rust+Go)

**Source:** `research-2026-10-03/REPORT.md` §3.1. **Status:** Partly. Request/response memory admission and result caps exist (`api-go/internal/mcpserver/backend.go:122-132`, `api-go/internal/mcpserver/server.go:50-63`); tool `max_chars` and output contracts exist (`api-go/internal/mcpserver/tool_impact.go`, `api-go/internal/mcpserver/tool_search.go`); re-budgeting is byte-identical and the 10k-row impact `used_chars` equals its wire bytes (`api-go/internal/toolbudget/apply_test.go`). Per-session `bytes_delivered`/`bytes_removed` counts exist in memory at the mcpserver session boundary (`api-go/internal/mcpserver/byteaccount.go`): `bytes_delivered` is the encoded size of each `tools/call` and `resources/read` result object after `finish` adds the content/`structuredContent` wrapper and `_meta` (so the wrapper `dispatch.structured` adds is counted), `bytes_removed` is the source bytes a reduced evidence projection withheld (`raw_bytes - projected_bytes`), and both stay off the wire with no result member, header, log line or usage-snapshot field. A response the transport drops after the session produced it (a cancelled SSE reply, a failed write) is still counted, and a paged `resources/read` expansion is counted as delivered and not netted against removed. Request arguments are not counted: they are admitted against the transient pool, bounded by the argument schema and the 8 MiB framing cap, and already reported per tool and client by `recordUsage`; the declared `max_chars` budget keeps its existing meaning, and no truncation default changes. Readback is `Session.OutputBytes()`, the counters hold numbers only (no argument text or result content), and `Session.SessionID()` names the account with the transport's `Mcp-Session-Id` when there is one, else the evidence connection id. Counting a result reserves the encoder's buffer against the request ledger first (`encodeReservation` + `ReserveReply`, twice the estimated final size because the buffer doubles), so the count is never an unadmitted copy; a result too large for the pool is left uncounted rather than refused or altered, and a measured count of a 64 KiB result is 12 allocations and under 512 B retained, with a 2× transient reservation (`BenchmarkRecordResult64KiB`, run on Linux/amd64). **Remaining:** the counts are in-memory only; nothing persists or reports them, and a session's account ends with the connection (stdio exit, or Streamable HTTP DELETE, eviction or idle timeout), so the persisted per-session histogram the contract names is still owed.

**Contract:** Keep each existing tool’s arguments and serialized result envelope within its declared wire budget, including JSON escaping and protocol wrapper. Truncate only at deterministic boundaries; repeated budgeting is a no-op. Record per-session removed/delivered byte counts. Implement at the Go MCP result/admission boundary (`mcpserver` server/transport and session store), with Rust outputs measured as serialized rather than in-memory structs. Overflow/never-fit stays a bounded refusal, not a partial success.

**Compatibility:** **OWNER DECISION.** Adding output members or truncating results changes wire behavior. Preserve current limits/fields initially; make histograms internal, and gate any wire metadata behind explicit opt-in/config until versioned. Never raise schema caps to pay for it.

**Acceptance:** Escaping-heavy JSON stays within exact encoded budget; re-budgeting a truncated envelope is byte-identical; 10k-row impact serialization differs from charged count by zero; per-session counters survive readback and do not leak arguments/secrets. Go gate; Rust gate for Rust serialization; budget gate owed if retained histograms affect resident memory (measure first).

### WS-N2 — Freshness `regressed` state (S, Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.1. **Status:** Implemented (OQ-N2 default). `Status` now has `Regressed` beside `Current`, `Behind`, `Diverged` and `Unknown`, and one `git rev-list --left-right --count indexed...head` classifies every relation (`rust-core/src/index/envelope.rs`): `(0,0)` current, `(0,n)` behind by n, `(n,0)` regressed (the indexed commit is ahead of HEAD and HEAD is its ancestor), `(n,m)` with both positive diverged, and any Git failure unknown. The legacy `status` field keeps its four words — a `Regressed` relation serializes as `diverged` there, so an exhaustive client of the old field sees no new value — and the additive `status_v2` field carries the versioned vocabulary including `regressed`, in every `freshness` block of search, explain, impact and ground. `Opened::coverage` keeps reporting `stable` only for `Current`; the rollback case is still not stable. The commit relation is cached per indexed commit with the TTL/watcher Git epoch and recomputed when that epoch moves, so a reset invalidates it; branch-name cache identity is still not used for index scope (`rust-core/src/indexcache.rs:25-28,1309-1319`).

**Contract:** Derive `regressed` only when indexed commit is not reachable from HEAD but HEAD is an ancestor of indexed commit; retain `diverged` for neither ancestor, `behind` for indexed ancestor, `current` for equality, `unknown` for Git failure/unborn ambiguity. Use one left/right count and preserve SHA-based cache binding. Implement enum/relation in `index/envelope.rs` and every consumer/schema in `index/reader.rs`, `index/mod.rs`, `search.rs`, Go bridge and MCP docs.

**Compatibility:** **OWNER DECISION.** New serialized enum value can break exhaustive clients. Recommend emit legacy `diverged` by default and expose `regressed` only through a negotiated/versioned freshness field until clients are audited; alternatively version the contract.

**Acceptance:** Forced reset makes indexed-ahead/HEAD-ancestor fixture `regressed`, not `current`; true divergence remains `diverged`; cache binding follows commit identity and invalidates on Git state. Rust gate; retrieval gate if freshness affects ranking; budget gate not owed (bounded Git work already has a 5 s child timeout, `envelope.rs:22-25`).

### WS-N3 — `unmapped_files` and unresolvable-target nulls (S, Go+Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.1. **Status:** Partly. Impact already has epistemic status and `graph: none` for no target, but `impacted_count` is a non-null `usize` (`rust-core/src/index/impact.rs:829-840`); Go `ImpactReport` has no `unmapped_files` member (`api-go/internal/workspaceops/workspace_reads.go:196-207`).

**Contract:** Existing `impact` accepts symbol or diff scope (`api-go/internal/mcpserver/tool_impact.go`); unresolved name-only target returns `impactedCount: null`, `risk: UNKNOWN`, with unresolved-target reason, not zero. Include changed source paths lacking mapped symbols in `unmapped_files`, ordered and deduplicated. Add nullable typed field in Rust impact output (`index/impact.rs`), translate through `workspaceops.ReadImpact`/`readRustSemanticImpact` (`workspace_reads.go:315,994`) and advertise via existing `impact` schema. Preserve evidence that a true empty resolved graph differs from unknown mapping.

**Compatibility:** **OWNER DECISION.** Null replaces numeric zero, and additive field changes response schema. Recommend additive `unmapped_files` immediately if schema cap permits; gate null/UNKNOWN semantics behind versioned/opt-in impact contract, defaulting legacy clients to current value until migration.

**Acceptance:** Name-only absent symbol serializes null/UNKNOWN; a changed unmapped fixture reports path; a resolved node with no edges remains a known zero. Go and Rust gates; retrieval gate; budget gate not owed unless response-size growth exceeds existing bounded result cap (measure).

### WS-N4 — Deterministic identity scheme (M, Go+Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.1. **Status:** Not implemented as proposed. Review anchors exist (`api-go/internal/workspaceops/review_anchor.go`) and symbol UIDs exist (`rust-core/src/index/uid.rs`), but no one versioned FNV-style identity helper shared by review and memory was located. N1/N3 may be in progress on `parity/ap-parity-n-a`; verify before implementation.

**Contract:** Define one versioned byte encoding `[version, kind, parts…]`, `0xff` separators, hash before filtering, no line/column. Review finding identity uses semantic finding kind/path/anchor parts; memory identity uses explicit stable claim identity parts, never mutable content or line number unless explicitly chosen. Implement shared, documented encoding at suitable Go/Rust boundary and migrate consumers without conflating vocabulary.

**Compatibility:** **OWNER DECISION.** Re-keying persisted findings/memories risks duplicate/lost references. Recommend dual-read old IDs, write versioned IDs for new records, and migrate only through explicit transaction with alias preservation; owner must decide one shared function vs shared primitive/two domain wrappers.

**Acceptance:** Line shift preserves ID; rename changes it; `[ab,c] != [a,bc]`; scheme version namespace cannot collide; property/fixture tests in Go and Rust. Go and Rust gates. Budget gate not owed (small deterministic hash, no retained cache).

### WS-N5 — Version-pinned index cache manifests (S, Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.1. **Status:** Partly. Index format and analyzer versions are persisted and checked (`rust-core/src/indexcache.rs:47,64`; `rust-core/src/index/mod.rs:967`); stats report schema/analyzer version (`index/mod.rs:1865`). A separate manifest version contract and explicit semantic-change bump rationale were not found.

**Contract:** Every reusable index/cache artifact records manifest schema and semantic producer version. Refuse absent/unknown/incompatible versions and rebuild; never deserialize/replay unversioned cache as current. Add central version constant/rationale and route every cache read through validation (`indexcache.rs`, `index/mod.rs`, hash/graph cache owners). Error is typed as cache miss/rebuild reason, not silent partial index.

**Compatibility:** **OWNER DECISION.** Existing cache deletion/rebuild increases first-query latency and transient CPU. Preserve current cache where version can be verified; invalidate only unverifiable or incompatible entries, with explicit rebuild status, not a new opt-in required for correctness.

**Acceptance:** Old manifest and absent-version fixtures are rejected/rebuilt; unchanged version reuses cache; semantic version bump forces rebuild. Rust gate; retrieval gate. Budget gate owed only if manifest persistence changes cache memory/size materially; measure cache disk and build peak.

## Memory — report 2026-10-03 §3.2

### WS-N6 — Governance CAS with a fencing token (M, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.2. **Status:** Partly. Governance mutations are transactional and serialized in SQLite (`api-go/internal/govstore/store.go`, `entries.go`); concurrency tests cover concurrent propose/verify (`govstore/concurrency_test.go:300`). No lease/fencing-token protocol tied to process liveness was identified.

**Contract:** Every propose/verify/promote/supersede/retract mutation carries monotonically increasing fencing token; transaction checks token and expected revision before transition. Lease expiry alone never authorizes takeover: reclaim only after holder process is proven gone; late holder’s token is rejected and only its own lease can be cleared. Implement in govstore transaction APIs (`entries.go`, lifecycle transition owners), with audit record for winner/refusal.

**Compatibility:** **OWNER DECISION.** Internal storage changes; external behavior becomes more conflict-prone under concurrent writes. Recommend transparent serialization for single-process clients, typed 409 for stale token, no new required client field (server generates token).

**Acceptance:** Dead writer lease reclaimed; late old-token write refused; concurrent promote/supersede gives one audited winner; cancellation/lock tests ensure no false reclaim. Go gate. Budget gate owed if lock service/process is resident; prefer SQLite/process-local bounded state and measure, no new process.

### WS-N7 — Echo-proof recall corpus (S, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.2. **Status:** Not implemented as proposed. Recall ranking/corpus exists (`api-go/internal/workspaceops/memory_recall.go:578`, `memory_rank.go`); session/run filtering exists but no caller-echo exclusion from IDF corpus was identified.

**Contract:** On `recall`, derive session from authenticated context, reduce score for that session’s prior query echoes, and exclude those echoes from corpus document-frequency computation. Do not accept caller-supplied principal/session as authority. Implement at `rankRecall` and IDF source (`memory_recall.go`, govstore ranking/query methods), with bounded session history and existing deterministic tie-breaks.

**Compatibility:** **OWNER DECISION.** Changes ranking for repeated searches. Recommend opt-in per workspace or new ranking mode initially; default existing ranking remains until offline retrieval eval proves no regressions.

**Acceptance:** A session repeating same query 20 times ranks true matches identically to fresh session; another session’s corpus stays unchanged; no session key means current behavior. Go gate and retrieval gate. Budget gate not owed if query history is bounded/persisted in existing store; if new retained corpus/index, bench-gate is owed.

### WS-N8 — Required scope, deny-by-default (S, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.2. **Status:** Partly. Writes derive scope from authenticated principal/request; unknown scope or missing narrower key errors (`api-go/internal/workspaceops/memory_scopes.go:43-51,66-82,113-127`). However empty visibility currently defaults to workspace scope (`memory_scopes.go:66-83`), and workspace reads are intentionally broad. Scoped visibility has server-side rules (`memory_scopes.go:133-189`).

**Contract:** Existing `remember` write surface (`mcpserver/tool_remember.go`) derives required scope server-side from principal; no client payload may select an arbitrary scope key. Every scoped `recall` read must bind storage query to authenticated workspace/principal and requested scope; explicit applicability required for cross-workspace results. Missing scope on a scoped operation and unsupported scope are 4xx/refusal, never fallback to default store. Enforce in `DeriveScoped`, `RecallRequest.validate`, and govstore selection.

**Compatibility:** **OWNER DECISION.** Making currently omitted write visibility invalid breaks clients (presently defaults workspace). Recommend maintain omitted visibility as legacy workspace scope for existing `remember` clients; require explicit scope only for new scoped-read/cross-workspace modes, with migration/major-version switch before flipping writes.

**Acceptance:** Missing scope refusal on new scoped operations; cross-workspace query returns only matching applicability; accepted filter cannot bind default workspace store. Go gate. Budget gate not owed (no new process/cache); review security gate/SECURITY.md alignment.

### WS-N9 — Unsupported operator is a hard error (S, Rust+Go)

**Source:** `research-2026-10-03/REPORT.md` §3.2. **Status:** Partly. Existing typed search modes and validation are closed (`api-go/internal/mcpserver/tool_search.go:20-45`); there is no general filter-operator/distance-metric contract found in current recall/search APIs (`rust-core/src/search.rs`, `memory_recall.go`).

**Contract:** For any future typed filter, parse an exhaustive operator enum (`eq|ne|in|nin`) and metric enum before storage/query work. Unknown operator/metric returns structured invalid-input 4xx; never drop filter or fall back unfiltered. Score mapping must be monotonic and metric-specific. Surface through existing `search`/`recall` arguments, not a new tool.

**Compatibility:** **OWNER DECISION.** Rejecting a value previously ignored may break callers, but silently ignoring filters is unsafe. Recommend reject unknown values from first release of any new argument; retain old behavior only for legacy requests that do not send that argument.

**Acceptance:** All four supported operators filter correctly; unknown operator is 4xx; metric property tests establish monotonicity and invalid values error. Go and Rust gates. Budget gate not owed (pure query validation).

## Deterministic review / issue-resolution — report 2026-10-03 §3.3

### WS-N10 — Gate-certified review coverage (M, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.3. **Status:** Partly. Closed coverage JSON type validates fields/path (`api-go/internal/review/coverage.go:8-36`), and review records bind change/finding lineage (`workspaceops/review_record.go:113-180`). The research requirement that every changed file is in a denominator and `clean` impossible while any is not-reviewed is not established by this parser alone.

**Contract:** Review request binds to resolved diff against first parent for merge commits; denominator includes all changed files. Return `not_reviewed[]` with closed reason enum for unreadable/oversized/excluded; verdict `clean` only when empty, otherwise incomplete (or failed for execution failure). Implement in review orchestrator/submission reconciliation and `review.Batch`, not solely decode (`api-go/internal/review/coverage.go`, `workspaceops/review_record.go`, `merge_approval.go`).

**Compatibility:** **OWNER DECISION.** New `incomplete` terminal state and stricter `clean` meaning affect consumers. Recommend add `coverage_complete`/`not_reviewed` while preserving existing verdict until API version transition; never report false clean in new flow.

**Acceptance:** unreadable/oversized file appears with reason and cannot yield clean; merge diff uses first parent; every changed path accounted exactly once. Go gate; budget gate not owed (bounded diff/review data; any stored coverage retention measured as part existing store budget).

### WS-N11 — Deterministic chunk retry (M, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.3. **Status:** Implemented (review build tag; OQ-N11 default one bounded retry for explicit transient classes).

- **Orchestrator:** the review-run orchestrator is `api-go/internal/review/run.go` (`Partition`, `Run`, `Policy`, `ErrTransient`, `ErrCannotFit`) with its workspace binding in `api-go/internal/workspaceops/review_run.go` (`PlanReviewChunks`, `RunReviewChunks`) and `xmustard-ops review plan`, all behind `-tags review`. It seals the change with the same bytes merge approval digests and partitions the diff at whole-file boundaries into deterministic chunks (fixed byte/line budgets, per-chunk content digests, diff-order ids), then reviews them sequentially.
- **Error classes:** classification is by type, never by text. `ErrTransient` is the only retried class, under a fixed attempt cap (2 by default, clamped to 4) and a doubling backoff bounded at 2 s, honoring cancellation; `ErrCannotFit` is terminal and attempted once; any other error is terminal. A part of the diff no chunk can carry (a section whose path cannot be read, or text before the first section) is `ErrCannotFit`, so a complete verdict never hides an unreviewed part of the change.
- **Seal classes:** a failure while sealing the change keeps its own class. `gitdiff.Run` reports the context's error when it ended, so a seal the deadline or a cancel stopped is `context.DeadlineExceeded`/`context.Canceled` (never retried), and `ResolveCommit` no longer folds a context error into `ErrBadRef`; invalid input and an unknown workspace keep theirs, and any other git failure is transient.
- **Verdict:** successful chunks publish beside the failed chunk ids/reasons, and the verdict is complete only when no chunk failed, so partial output never reads as a clean run.
- **Process/network posture:** the plan binds the change through the hardened git reads `review approve` and `review anchor` already make; it adds no model call and no network, and the retry loop starts nothing. No existing synchronous path retries by default, and the work is sequential.
- **CLI:** `xmustard-ops review plan` checks each chunk against the bounds the caller asked for, so a single section over them is reported `cannot_fit` and fails the run.

**Contract:** Existing review execution partitions work deterministically; retry only transient/fallback-eligible chunk failures under fixed attempt cap and backoff; non-fit is distinct terminal error, never retried. Persist/publish successful sibling chunks, list failed chunk IDs/reasons; overall run cannot be clean while any chunk failed.

**Compatibility:** **OWNER DECISION.** Partial findings and run status are additive. Recommend do not retry existing synchronous API by default; expose explicit retry policy on new review-run orchestration, preserve successful results in existing response.

**Acceptance:** One transient chunk succeeds on bounded retry; non-fit is attempted once; sibling success published beside failure list; no unbounded loop, cancellation honored. Go gate; budget gate owed if parallel workers/processes are added (prefer sequential bounded retry and bench-gate only if allocation/process count moves).

### WS-N12 — Structural pattern lane for rule findings (M, Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.3. **Status:** Partly. `search` already has structural `pattern` mode and ast-grep-backed matching (`api-go/internal/mcpserver/tool_search.go:20-45`), while persisted review finding rule packs, relational predicates, and stable fingerprints are not evidenced.

**Contract:** Keep matching on the existing Rust/indexed tree-sitter facts and existing `search` tool; add versioned declarative rule-pack input, bounded AST predicate evaluation, and findings with path/range/fingerprint. No executable rule code or model-generated rule evaluation. First implementation should be local/admin-supplied packs; report unsupported language/predicate explicitly.

**Compatibility:** **OWNER DECISION.** New rule-pack schema/output is additive; keep current `pattern` semantics unchanged and put rule-finding lane behind opt-in until pack format is versioned.

**Acceptance:** Data-only rule finds fixture with exact file/line/character range and stable fingerprint; malformed/unknown predicates fail closed; no model/provider invocation. Rust gate, Go gate for API/schema, retrieval gate if ranking changes. Budget gate owed if rule packs or ASTs are retained/resident; measure bounded pack size and peak.

## Multi-agent — report 2026-10-03 §3.4

### WS-N13 — Delegation does not inherit approval (M, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.4. **Status:** Implemented (2026-12-07, OQ-N13 default: a delegate is a separate principal and approval is never inherited). Auth actors and role checks already existed; delegation now does too. `Principal`/`TokenIdentity`/`tokenRecord` carry `DelegatedBy` and `Capabilities` (`api-go/internal/workspaceops/auth.go`), minted only through an explicit `delegated_by` claim (no default identity inference): the parent must name an existing, other, undelegated principal, every capability must be a real role the parent holds itself, and neither `human-approver` nor `admin` is delegable, so the delegate's roles must fit the granted scope or the mint is refused. Delegation is one level (a delegate may not delegate again). Resolution caps a hand-edited record wider than its grant, drops any non-delegable role even there, and marks it (`DelegationExceeded`); the auth middleware refuses such a token with a `delegation_refused` audit (`main.go`), and `whoami` names `delegated_by`/`capabilities`. Approval is never inherited on any surface: `IsHumanApprover` returns false for a delegated principal, and `memoryCaller.actor`, `hasLifecycleAuthority` and `isHumanApproverActor` refuse a delegate the approver and admin bits, so a delegate cannot retract/restore, write policy-protected memory, or cast a verdict that `humanApprovals` counts. The governance transition refuses a delegated self-verify (`checkDelegationDistinct`, `memory_provenance.go`): a delegate cannot verify a write under its parent (nor its parent, nor a sibling delegate of that parent), and a refusal is audited as `delegation_verify_refused`; the lineage is recorded with the write (the propose/edit event's `delegated_by`), not read from the live token store, so a revoked or re-minted token does not change an existing write's lineage. The approval queue filters with the guard's read-only half (`delegationBlock`) and writes no audit for a vote it never casts. Direct-call behavior is unchanged: an entry under an ordinary token keeps the author-exclusion rule, so its author's own vote is still recorded but never counts.

**Evidence:** `api-go/internal/workspaceops/delegation_test.go` (separate identity and capped listing; refuses a wider role, an unknown capability by name, a missing/unknown/self/case-variant/undelegated parent, capabilities without a parent, a capability the parent lacks, and a second-level delegation; refuses the human-approver and admin capabilities; a hand-edited wider record is capped, marked and never an approver; a delegated proposal is refused by the delegate, its parent and a sibling delegate, each audited, while two independent peers promote it; an ordinary author's own vote still does not promote; a delegate of a human token cannot sign or pass the protected-write check, and cannot retract; the lineage survives revoking and re-minting the delegate; a delegated approver's queue drops the vote the guard would refuse without auditing it; rotation keeps the delegation) and `api-go/cmd/xmustard-api/delegation_route_test.go` (the same over HTTP, including the audited `delegation_refused` 403 for a hand-edited record, the refused approver-capability mint and the refused approver lifecycle route).

**Contract:** Every delegated principal gets distinct authenticated identity, role, approval state, and audit attribution. Parent may delegate scoped capabilities, but approval is never inherited; proposed memory’s author is delegate, verifier is independently authorized principal. Validate at API auth middleware and governance transition (`mcpserver`, workspaceops actor binding, govstore vote transaction).

**Compatibility:** **OWNER DECISION.** Existing integrations may represent child calls under parent token. Recommend preserve current direct-call behavior; delegation claims must be explicit and cannot gain approval through parent token. No default identity inference.

**Acceptance:** delegated agent cannot self-verify through parent token; refusal audited; independent verifier succeeds; parent direct approval rules unchanged. Go gate; budget gate not owed unless delegation workers spawn resident processes (no new workers proposed).

### WS-N14 — Task ownership as a first-class edge (M, Go+Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.4. **Status:** Partly. Goal runtime has parent/child execution and ownership machinery (`rust-core/src/goalruntime.rs`, `rust-core/src/ownership.rs`); no durable task-ownership edge contract mapping abort/holds into existing graph was verified.

**Contract:** Add typed ownership edges among task/run IDs to existing goal runtime and evidence lineage; parent cancellation aborts owned children, child completion releases parent hold, dependency graph derives from recorded edges, not model prose. Enforce bounded child count/depth and propagate cancellation through existing process-group timeout.

**Compatibility:** **OWNER DECISION.** Auto-aborting children changes existing run cancellation behavior. Recommend opt-in structured ownership for new goal plans; legacy unowned children retain current semantics until explicit migration.

**Acceptance:** Abort parent terminates owned child group; completed child releases hold; edge query exactly reflects persisted state; cancellation works under deadline. Rust and Go gates. Budget gate owed if concurrency/process count changes; enforce existing process budget, measure peak/RSS.

## Runtime under 100 MB — report 2026-10-03 §3.5

### WS-N15 — Non-default compaction paths are tested (S, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.5. **Status:** Implemented (OQ-N15 default). Session snapshots/handoff/compaction markers exist (`api-go/internal/workspaceops/session_snapshot.go:494`; `docs/plans/2026-09-25-parity-build-plan.md:2517-2594`); every adapter's compaction policy is now declared in `api-go/internal/compaction/policy.go` and the full adapter matrix is in `policy_test.go` (2026-12-07).

**Contract:** Each context-carrying agent path must declare explicit condenser or explicit “no compaction supported”; planner construction rejects missing policy for paths expected to compact. Test all profile/plugin adapters, including non-default branches, using synthetic pressure crossing threshold and verify compacted bounded result.

**Compatibility:** **OWNER DECISION.** Rejecting previously accepted raw planner specs can break integrators. Recommend warning/telemetry for existing paths, require explicit policy for newly registered paths, and opt-in rollout before hard failure.

**Acceptance:** Table-driven adapter/profile matrix proves each configured compacting path compacts; missing condenser is rejected; no-compaction paths are explicit. Go gate and Pi adapter check if extension schema touched. Budget gate owed if compaction changes retained memory; measure compaction idle and peak against target.

**Record (2026-12-07).** Implemented to the OQ-N15 default: a policy is required for newly registered compacting paths, and no existing path changed behaviour. The library's own table now declares one of exactly two things for every adapter, and nothing has an unset state.
- *`api-go/internal/compaction/policy.go`.* A `Policy` is either a condenser (`Format` names a key of `Formats`) or an explicit no-compaction statement (`NoCompaction` plus a `Reason` saying what the client does instead). `Register` is the registering constructor: it refuses a zero policy (neither), a declaration that is both, a no-compaction one with no reason, and a compacting one whose format this package does not implement; it also refuses a second registration of the same adapter, so a policy is never silently replaced under a running caller. `LookupPolicy`/`Policies` read the table, and `RequireAdapters` returns an error naming every adapter that has no declaration.
- *The shipped table.* `shippedPolicies` declares condensers for `claude` (`anthropic`) and `pi` (`pi`), and explicit no-compaction, with a reason, for `codex`, `cursor`, `opencode`, `letta`, `mcp` and `http` — the six entries of `evidence/clientPolicies` plus the hook clients. (`opencode`'s reason names the plugin's own masking in its session context hook, which is the client's real path; the Go library compacts nothing for it.) Package `init` runs every shipped entry through `Register`, so a malformed declaration fails at start-up. Adapter names resolve through `evidence.LookupClient`, so `claude-code` is `claude`.
- *`NewCondenser(client, opts)`* is the client-keyed entry point the HAR-09 gateway is meant to call: it refuses `ErrUnknownAdapter` when nothing declares the client and `ErrNoCompaction` when the client declared that it has none, so a compacting caller cannot mistake an untouched history for a compacted one. `Condenser.Compact` runs one pass through the declared `Format`; a nil condenser returns `ErrNoCompaction`. This is the one place the row's "planner construction rejects missing policy" is enforced. No daemon path compacts history at run time: the HAR-09 gateway is not built in this tree, so there is no production compaction caller yet; the only daemon import is the startup declaration check below, which runs once.
- *Daemon startup interlock (additive, no behaviour change).* `cmd/xmustard-api/main.go` builds the served adapter list (`evidence.ClientNames()` plus every `hooks.Client`'s name and format) and calls `compaction.RequireAdapters` in `loadServerConfig`; `validateStartup` returns that error. It cannot fail for the shipped table, so the daemon behaves exactly as before; it refuses a build that adds a conversation-carrying adapter with no declaration. That is the live registration check; the evidence table itself is untouched.
- *Tests.* `compaction/policy_test.go`: every name `evidence.ClientNames()` accepts has a policy, and no policy names a client the evidence table lacks; the two condensers name their formats with no no-compaction flag, and the six other adapters are no-compaction with a non-empty reason; `NewCondenser` refuses an unknown client, the empty name and each of codex/cursor/opencode/letta, resolves `claude-code` to `claude`, and a nil condenser is refused; `Register` refuses every incomplete/contradictory declaration and a repeat registration, and accepts a new condenser and a new no-compaction adapter additively (removed after the test). `TestAdapterMatrixCompactsUnderPressure` is the row's matrix: it walks `Policies()`, drives each compacting adapter through its declared format with a synthetic ten-exchange history past `TriggerBytes` (4 KiB) in both `anthropic` and `pi` shapes, and asserts the real compaction invariants, `Replaced > 0`, one retention, output under half the input bytes, and a second pass that changes nothing and retains nothing; each no-compaction adapter must return `ErrNoCompaction`, and every `Formats` key must be covered by an adapter. `TestPolicyMatrixBelowTriggerIsANoOp` pins the other side of the threshold. `cmd/xmustard-api/compaction_policy_test.go`: startup passes with the shipped table, every served adapter resolves to a policy, and a build carrying an undeclared adapter fails startup with the check's error.
- *Budget gate.* Not owed: this is a policy table of eight small structs plus pure functions, no per-call cache, no process, and no runtime path compacts, so retained memory does not move. Measured cost is the table itself (under 1 KiB), not compaction peak.
- *Pi adapter check.* Not owed: no file under `integrations/` and no extension schema changed.

### WS-N16 — Compile-once hook matchers (S, Go)

**Source:** `research-2026-10-03/REPORT.md` §3.5. **Status:** Implemented (OQ-N16 default). Hook adapters describe matcher semantics (`api-go/internal/hooks/cursor_hooks.go:43-59`), but Cursor matchers are fixed strings; the daemon's own optional compile-at-registration matcher pipeline is `api-go/internal/hooks/matcher.go` (2026-12-07). Existing `path.Match` use should be assessed per adapter before claiming.

**Record (2026-12-07).** Implemented to the OQ-N16 default: user-defined matchers are compiled once at registration, and the fixed built-in tables (`cursorMatchers`, `codexMatchers`, Claude Code's `hooks.json`) are untouched, so the Cursor client's native matcher contract and every shipped hook file are byte-for-byte what they were. The daemon's own narrowing is `XMUSTARD_HOOK_MATCHERS`: a JSON array of `{"client","event","matcher"}` objects, read at startup by `hooks.CompileMatcherSet` (`api-go/internal/hooks/matcher.go`) and stored as an immutable `*hooks.MatcherSet` on the hook server. The syntax is Codex's own matcher syntax — empty or `*` matches every call, a `|`-joined list of tool names is an exact-match set, anything else is a Go RE2 regexp — so an operator can paste a Codex matcher. `loadServerConfig` compiles the environment once at startup and `validateStartup` returns its error (`api-go/cmd/xmustard-api/main.go`), and that compiled set is the one `newAPIHandlerForWithMatchers` hands to `registerHookRoutesWithMatchers`, so the daemon parses the variable once and nothing on the event path does; an invalid pattern, an empty alternative, an unknown client or event, a matcher on an event that carries no `tool_name` (SessionStart and the like), an unknown JSON field or more than `MaxMatcherEntries` (1024) entries is a **startup error**, never a route that silently matches every call; the plain `registerHookRoutes` that a test or an embedding builds the table with still compiles the variable itself and panics on the same error, so a path that skips `loadServerConfig` refuses rather than serving match-all. Either way every compile happens while the table is built, never per event. The event hot path (`hookServer.handle`) only calls `MatcherSet.Matches`, which reads the compiled value; nothing per event parses or compiles a pattern, and a matcher the event declines answers empty (fail open, `hook_usage.matcher_rejected` counts it), so the client keeps its native output. An event with no configured matcher matches every call, which is the pre-row behaviour, so the change is additive and opt-in. No child process is introduced: the daemon starts none for a hook and this row adds none. Tests: `api-go/internal/hooks/matcher_test.go` pins the syntax, the refusals (invalid regexp, lookahead, empty alternative, non-name without metacharacter, over-length, unknown client/event/field), the per-event OR of several entries, the handler-name alias (Cursor's `postToolUse`), a 1,000-call burst that compiles nothing (`CompiledPatterns`), and 16 goroutines reading one set (the package test) — the route test adds 8 goroutines of concurrent event calls under `-race`; `api-go/cmd/xmustard-api/hooks_matcher_test.go` pins the route-level contract: an invalid pattern failing startup closed, a matcher that declines a call answering empty and an unconfigured event left as before, 2,000 event calls compiling nothing after registration (`hooks.CompiledPatterns` counts the real compiles), and concurrent event calls that all agree under `-race`. Budget gate: not owed — the compiled set is bounded at 1,024 entries of at most 512 bytes each and holds no per-event state, so it adds a small fixed amount of memory and no process.


**Contract:** Parse/validate any configured matcher once when hooks register/discover; store compiled immutable matcher and use it in event hot path. Invalid matcher rejects registration/config (not match-all). No per-event regexp compilation or child process introduced. Keep Cursor client’s own native matcher contract intact.

**Compatibility:** **OWNER DECISION.** Invalid patterns that previously matched differently may now be refused. Recommend preserve fixed built-in matchers; compile only user-configurable patterns and report configuration error before events.

**Acceptance:** 1,000-hook burst has zero matcher compile allocations after registration; invalid pattern fails closed; concurrent event calls safe. Go gate; budget gate owed only if matcher cache is retained and large—measure memory/allocation; no new process.

### WS-N17 — De-retain after serialisation (S, Go+Rust)

**Source:** `research-2026-10-03/REPORT.md` §3.5. **Status:** Implemented (measurement). The drop discipline already existed (per-file tree and facts dropped, build connection closed, scan candidates freed before the segment write); what the row's acceptance asked for and did not have was a retained-heap proof. `rust-core/src/index/retained.rs` plus `rust-core/tests/retained_heap.rs` now measure it on Linux across all three serialization paths and the record below holds the numbers.

**Contract:** After producing serialized index/cache bytes, drop parsed/tree-heavy intermediate ownership before publishing long-lived cache; avoid reference cycles or duplicate retained backing buffers. Keep output bytes and immutable minimal metadata only. Apply to specific measured hot serialization path, not indiscriminate arena redesign.

**Compatibility:** No client-visible default change if serialization is byte-identical. Any cache data change must preserve version check (N5).

**Acceptance:** Retained-heap test/measurement after forced serialization proves source tree no longer reachable; serialized bytes and reload semantics unchanged. Rust/Go gate as touched. Budget gate owed because this row is specifically memory/retention: report before/after Linux RSS/dirty memory; never infer from macOS.

**Implementation record (branch fix/w1-n17, 2026-12-07).** A measurement, not a refactor; OQ-N17's default (no refactor until a retained-memory regression is reproduced) is respected.

- *What was built.* `rust-core/src/index/retained.rs` is an inert-by-default probe. A test turns it on (`begin`); the counting allocator that feeds it lives in the test (`tests/retained_heap.rs`), as in `tests/exactscan_memory.rs`, because the library is `#![forbid(unsafe_code)]`. The probe tracks the live Rust heap by address, owns each tree-sitter parse in a `TrackedTree` newtype (the constructor registers the root-node id, its own `Drop` deregisters it, so moving the tree into a longer-lived owner keeps it registered), and reads a checkpoint just before each serialization. It is not a general reachability proof: a `tree_sitter::Tree` cloned through `Deref` is a second handle the probe never registered, and the module doc says so. Hooks sit at three of the four tree-sitter parse sites — the three on the measured paths (`index/extract.rs`, `index/lang/tags.rs`, `treesitter.rs`); the fourth, `syntaxcheck.rs`, is not on a measured path and carries no guard — and at each segment/`store_graph` write; with no test active each hook is a couple of relaxed atomic loads with no allocation and no syscall, and the segment size's `stat` is skipped.
- *Measured paths (the row's "measured hot path").* (1) `index build`'s graph segment, written from a fresh connection after the build connection closes (`index/mod.rs` `full_build` → `write_graph_segment` → `csr::write_segment`); (2) `index update`'s incremental segment (`index/mod.rs` `incremental`); (3) the shared symbol-graph cache's `store_graph` (`indexcache.rs`, the row's second named site), which streams the graph after the per-file feature cache is written. `store_graph` and `store_features` both stream through the same `store_json` (`indexcache.rs:1491`); `store_features` has no checkpoint of its own, so trees at that point are covered only by the whole-run `tree_parses == tree_drops` check.
- *Proof.* `tests/retained_heap.rs::no_parsed_tree_or_fact_set_survives_the_segment_write` builds 401 files cold and asserts, at the `BeforeSerialize` checkpoint: `trees_live_at_checkpoint == 0` (zero trees that the parse sites handed out are still owned somewhere), `retained_before_serialize <= min(baseline, retained_after_scan_release) + 8 KiB` with `retained_after_scan_release <= baseline + 8 KiB`, `tree_parses == tree_drops`, the segment is on disk and larger than 400 bytes, and the parse phase rose above the serialization point. The baseline arm is what catches per-file retention: a fact set the file loop leaked into a longer-lived owner is live at *both* post-loop readings, so a bound between them alone passes (the earlier record's error); the pre-loop baseline does not rise with the leak, so the `<= baseline` arm rejects it. The post-release arm keeps the allowance from counting the scan's freed candidates as retention. The bound is the pre-serialize heap, not a per-file byte count: the slack is for the edge/FTS phases' own residual state plus the writer's read buffers. `a_simulated_per_file_leak_fails_the_retained_bound` proves the bound bites: a 64 KiB allocation held from the edge phase (the shape of ~160 B per file over 401 files) is explicitly asserted to pass a post-release-only bound and to fail the shipped bound. `a_tree_moved_into_a_longer_lived_owner_stays_registered` proves the tree count follows ownership: a tree moved into a `Vec` keeps its registry entry, so `trees_live_at_checkpoint == 0` would reject it, and dropping the owner deregisters it. `an_incremental_update_holds_no_tree_when_it_serializes` and `the_symbol_graph_cache_holds_no_parsed_tree_when_it_stores_the_graph` repeat the tree-reachability half on the other two paths, each first asserting a tree was actually parsed so a vacuous pass fails. The figures are from the Linux build box (debug test binary); the tests are `ignore`d off Linux, since the row says never to infer this from macOS.
- *Numbers (Linux, Rust heap in bytes; one run of the debug test binary, and the absolute readings vary by a few KiB run to run).* `index build`, 401 files: baseline (start of the parse phase, scan candidates still live) 40,633; parse peak 100,239; retained just after the file loop's writer and the scan's candidates were freed (`retained_after_scan_release`) 3,596, and just before the segment write 3,123. The two arms are `retained_after_scan_release <= baseline + 8 KiB` and `retained_before_serialize <= min(baseline, post-release) + 8 KiB`. Read against these numbers: the file loop ended 37,037 B *below* the heap it started from, so nothing per file replaced the freed scan candidates, and the pre-write reading is 473 B under the post-release point. The detecting arm is the first: a per-file leak raises the post-release reading while the pre-loop baseline never saw it, so the leak must exceed the candidates' freed bytes (about 45 KiB here, ~113 B per file over 401 files) to fail; the second arm catches only state created after the loop (the edge phase) and what the supplied 8 KiB slack allows. This is a bound on the whole pre-serialize heap, not on one file's facts. Segment 135,683 bytes; trees parsed/dropped 401/401 (trees the parse sites owned), 0 live at the checkpoint. `index update`, one file changed of 121: baseline 81,341; parse peak 108,792; retained before the segment write 104,972 (the update's own in-place bookkeeping, not parse state); segment 41,078 bytes; trees 1/1, 0 live. Symbol-graph cache, 301 files: trees 301/301, 0 live at `store_graph`; retained there 300,880 bytes, which is the graph payload being serialized, not source state.
- *Budget gate (row's requirement).* `make bench-gate` is not owed: every shipped hook is a relaxed atomic load (plus one boolean compare) with no allocation, process or syscall, so no persistent allocation, resident process or process count changes, and the named hot path's RSS line is the check. The shipped path is unchanged: every hook is a couple of relaxed atomic loads with the probe off (no allocation, no syscall), and the segment-size `stat` is skipped. The named hot path is the release `index build` of 5,000 files, measured by `rust-core/tests/index_build.rs::build_of_5000_files_has_no_file_cap_and_peaks_under_25_mib` (the heavy-slot RSS line, run through `make check-rss-lines`). Before, at `f7d495dd`: dirty peak 4.0 MiB / RSS peak 18.6 MiB (carried from that earlier record, not re-measured on this run). After, at this branch's head (run 2026-12-07, `make check-rss-lines`, release binary, Linux build box): dirty peak 4.0 MiB / RSS peak 18.3 MiB — unchanged within the run-to-run spread (separate runs of the same binary read 17.0-18.3 MiB) and under the 6 MiB dirty / 25 MiB RSS lines. Both `make check-rss-lines` tests passed at this head.

## Engine — report 2026-10-03b §3.1

### WS-N18 — Edit-location prediction (M, Rust)

**Source:** `research-2026-10-03b/REPORT.md` §3.1. **Status:** Partly. The stage and the marker are built and tested (opt-in; OQ-N18 default `lower_bound` unless completeness is proven), but the row's ContextBench acceptance is **not measured**: the reported coverage/precision comes from a 10-case own gold set, which is a stand-in, not ContextBench's verified subset. See the record's *Open question* below. The stage is a resident `symbolgraph edit-location` member (`rust-core/src/index/editloc.rs`) that reads only `index.db` (the chunk postings, chunk rows and symbol table) and never the working tree. `api-go/internal/workspaceops/edit_location.go` binds it to a workspace through the same identity-stamped read search uses, and the issue context packet carries it as an opt-in additive member (`?edit_locations=true` on `GET .../issues/{id}/context`); the default packet is byte-identical to before this row. The vendor-neutral, checked-in gold set (`scripts/bench/editloc-gold/cases.json`, measured by `scripts/bench/editloc_gold.py`) reports coverage and precision and is not a competitor benchmark.

**Contract:** Add optional retrieval stage consuming issue text plus indexed candidates, returning ordered `{path,symbol,line_span,score/reason}` with completeness `exact|lower_bound`; never scan live tree to discover candidates and never claim zero when index lacks region. Expose via existing `search`/`ground` result fields or internal retrieval API; candidate cap, deterministic no-model path required.

**Compatibility:** **OWNER DECISION.** New prediction result can imply stronger completeness than existing search. Recommend opt-in and additive field; default existing search unchanged.

**Acceptance:** ContextBench verified subset coverage/precision measured; no-symbol region reports lower_bound; same input byte-identical without model. Rust gate and retrieval gate. Budget gate owed if new index structures persist; benchmark transient candidate memory and cap.

**Implementation record (branch fix/w2-n18, 2026-12-07).** OQ-N18's default (opt-in, `lower_bound` unless completeness proven) is respected; no existing search or ground default changed. Two acceptance points hold — a no-symbol region reports `lower_bound`, and the same input is byte-identical without a model; the ContextBench-subset point does **not** hold (see *Open question*).

- *What was built.* `rust-core/src/index/editloc.rs` adds `symbolgraph edit-location <root> <workspace_id> <issue_text> [--limit=N]`, resident in the worker like the other read-only members. It tokenizes the issue text with the index's own tokenizer (`fts::query_terms`, `chunks::tokenize_into`), reads the code lane's BM25 pool (`fts::lanes`), resolves each hit's chunk to its owning declaration by UID (`symbols.qualified_name`), deduplicates by UID, scores a candidate as 30 per query term in the symbol name + 10 per term in its path + 25 when the region carries every term + its lane rank, and sorts by a total order (score, path, span, name path, lane rank). The cap is `MAX_CANDIDATES = 20`. Nothing reads working-tree text, a clock, a hash seed or a provider to discover or rank a candidate: the prediction members (`candidates`, `total`, `candidates_truncated`, `completeness`, `causes`, `query_terms`) are byte-identical for the same request and the same tree, which the stage's own `the_same_request_has_a_byte_identical_prediction` proves. The one working-tree fact it observes is the freshness pass every navigation answer runs — size and mtime of the listed paths, no content — so a candidate edited since indexing is disclosed as a `lower_bound` (`an_edit_since_the_index_is_a_dirty_result_path_and_a_lower_bound`); the gold script's second-call check compares the same members plus that dirty-path list, never the clock. `api-go/internal/workspaceops/edit_location.go` calls it through `rustcore.RunSymbolgraph` after `ensureCodeIndex`, so the read carries the repository identity key the index was brought to.
- *Completeness (`exact | lower_bound`).* `classify(&Inputs)` is a pure function of the answer's own facts. `exact` requires: the code index answered (not the legacy graph), its commit relation is `current` (it holds HEAD), no listed candidate path changed on disk since it was indexed (the freshness pass that every navigation answer runs stats the listed paths; a clean commit relation with a dirty working tree is a daily state while an agent works, and an edited path may have moved while newer code there was never searched), its coverage is complete and not truncated, no term past `fts::MAX_TERMS` (12) was dropped, at least one indexed region matched, the BM25 pool was not filled to its bound (`LANE_POOL`, 60 chunks — a full pool may have ranked only a sample), the **best-ranked** region has an indexed declaration, and neither the page nor the cap of 20 cut the list. Every other state is `lower_bound` with an ordered, non-repeating `causes` list, so a missing index, a behind index, a dirty result path, coverage losses, dropped terms, an empty answer, a cut pool, an unsymboled top region and a cut page each name themselves. An empty issue text is `lower_bound` with its own cause: nothing was searched. Only the best-ranked candidate's declaration decides `exact`; a gap chunk at rank 2 is a region listed beside a located symbol, not a missing symbol for the location the answer points at (`a_listed_region_without_a_symbol_is_a_lower_bound`). A complete index that matches no term is `lower_bound`, never an exact zero, and says so (`a_complete_index_with_no_hit_is_never_an_exact_zero`). One-character words and digit-only runs are not searched by the index's query path (`fts::all_terms`, which `search` also uses); a query of only those searched no term and is a named `lower_bound`, not a dropped-term count (`a_query_of_short_terms_has_no_searchable_term`).
- *Exposure.* The issue context packet (`GET /api/workspaces/{ws}/issues/{id}/context`) gains an optional `edit_locations` member and an `Edit locations (<marker>):` prompt section, both present only under `?edit_locations=true` (`?edit_limit=` is bounded to 1–20 and refused with a 400 outside it, before any core runs). `workspaceops.BuildIssueContextPacketWith` takes the request context, so a client disconnect cancels the core call and the request's budget scope is carried; it leaves the default packet byte-identical; a prediction that cannot run is reported in its own `causes`, never as a packet error. The Go binding normalises any completeness marker but the literal `exact` or `lower_bound` (an omitted member, an unknown future value) to `lower_bound` with a cause naming it, so OQ-N18's default holds at the boundary too and the prompt never renders `Edit locations ():`. No MCP tool schema changed, so the `tools/list` byte caps are untouched.
- *Measured coverage/precision (own gold stand-in).* `scripts/bench/editloc_gold.py` over `scripts/bench/editloc-gold/cases.json` on the Linux build box, release core, the `scripts/bench/gold/repo` fixture (14 files): coverage@1 10/10 (1.000) with precision@1 1.000; coverage@3/5/10 10/10 with precision 0.600 / 0.388 / 0.224. The marker split is pinned per case (`expect_exact` / `expect_lower_bound`) at the script's top-10 page: 5 of the 10 cases are `exact`, 5 `lower_bound` (`go-session`, `go-retry`, `rs-lru`, `rs-query`, `ts-currency`), each because the page of 10 cut a candidate list longer than 10 or 2 terms fell past `fts::MAX_TERMS`; a drift in any marker fails the run. These are internal stage numbers over a 10-case own gold set and **not** ContextBench's 500-instance verified subset. The issue wording names its gold function, so coverage@1 mostly restates that the stage locates a symbol named in its input; it is a regression floor, not a calibration of `exact`.
- *Open question (gold provenance) — for the owner.* OQ-N18 leaves the gold subset's provenance open ("N18 gold subset provenance and `exact|lower_bound` calibration threshold"). This row resolved it as an own, checked-in 10-case gold by borrowing OQ-N30's default (vendor-neutral own/versioned gold, ContextBench cited as reference), but OQ-N30 is the decision for WS-N30, not WS-N18, so that substitution was made without the owner. The open choice is: run ContextBench's verified subset and record its numbers before claiming this row's acceptance, or accept the own gold as the standing stand-in and record that the ContextBench acceptance is deliberately unmet. Whichever the owner chooses, the row's Acceptance line should be updated to match before its status moves to Implemented.
- *Gates.* Rust gate green (`cargo fmt --check`, `cargo clippy --all-targets` with no warning in the new code, `cargo test` 512 lib + every integration binary). Go gate: `gofmt -l api-go` empty, `go vet ./...`, `go build ./...`, and the touched packages' tests green except the nine known session-import fixtures dated September 2026. Retrieval gate (`make bench-retrieval`) is untouched by the change — no `search` lane or ranking changed — so it is run as the usual regression check, not to re-baseline. Budget gate: no new persisted index structure and no new process (the member is resident, reads `index.db` only, and holds at most `LANE_POOL` text hits plus `MAX_CANDIDATES` candidates), so the row's condition for owing it is not met; the measurement above is the transient candidate cost.

### WS-N19 — SCIP import at the boundary (M, Rust)

**Source:** `research-2026-10-03b/REPORT.md` §3.1. **Status:** Partly. SCIP precise-lane ingestion is already specified as WS-46 (`docs/plans/2026-09-25-parity-build-plan.md:3889-3905`); no completed SCIP importer was confirmed in current `rust-core/src` search. This is a boundary conversion, not SCIP-shaped storage.

**Contract:** One-shot import of SCIP index to current symbol graph; record `provenance=scip`, SCIP/indexer version per imported node; no JVM start, no SCIP modification semantics. Validate input/version/checksum and reject stale import against repository identity/freshness. Implement at WS-46 Rust index ingest boundary and reuse graph nodes/edges, not new MCP tool.

**Compatibility:** **OWNER DECISION.** Imported graph can alter search/impact results. Recommend explicit import command/opt-in per workspace and keep existing index lane default until freshness/provenance shown.

**Acceptance:** rust-analyzer SCIP fixture imports without JVM; nodes carry provenance/version; stale input reports freshness regression once N2 contract decided. Rust gate, retrieval gate. Budget gate owed if imported graph increases persisted index/resident graph; measure index size/RSS.

### WS-N20 — Engine index-status truth (S, Rust+Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.1. **Status:** Done (2026-12-07, OQ-N20 default). `rust-core/src/index/status.rs` builds one payload — `{provenance: live|snapshot|advisory, generation, observed_at}` plus file/chunk/symbol counts — from the answering generation's own stored coverage (`reader::Snapshot::status`), so a resident snapshot that trails the store reports its own counts and never a newer store's. `provenance` is `live` for a one-shot read, `snapshot` inside `serve`, `advisory` when no readable index answers, and advisory unknown is serialized `null`, never `0`. It ships on `index stats` as `status` (`live`), on `symbolgraph coverage` as `index_status` (from the same source search/explain/impact read), and through the existing ground route as `ground.index_status`, so no new tool or route is added. Tests: `rust-core/tests/index_status.rs` (a snapshot pinned at generation 1 keeps its own generation-1 counts after the store advances to generation 2 and never borrows the newer rows or drops to 0; `index stats` mid-update reports null counts rather than a mix; absent is advisory/null versus an empty tree's honest zeros), `status.rs` unit tests, and Go `TestGroundCarriesIndexStatusOfTheAnsweringGeneration` / `TestGroundReportsMissingOrUntrustedIndexStatusAsUnknown` / `TestGroundCarriesIndexStatus` / `TestRenderGroundIgnoresIndexStatusObservedAt` / `TestIndexStatusKeepsEveryCountAtTheCountsRung`. `index stats` reads generation and coverage in one read transaction and nulls the counts while `incremental_in_progress` is set; `observed_at` is the answering call's time for every provenance.

**Contract:** One source computes files/chunks/symbol counts from the index generation answering the request, with `{provenance: live|snapshot|advisory, generation, observed_at}`. Do not combine snapshot counters with a live store as if consistent. Missing/unreadable index is unknown, not zero. Keep existing diagnostics/status routes and Go core bridge; no new tool.

**Compatibility:** **OWNER DECISION.** Provenance fields additive; correcting stale zeros changes values. Recommend add provenance and keep existing counts, but serialize unknown as null in versioned response rather than zero.

**Acceptance:** stale snapshot cannot return 0 counts for populated index; response provenance/generation match serving snapshot; absent index is distinguished from empty populated index. Rust and Go gates. Budget gate not owed unless status caching is added; avoid resident polling/timer.

## Memory — report 2026-10-03b §3.2

### WS-N21 — Promotion-time drift check (M, Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.2. **Status:** Partly. Memory drift checks/reverification on recall exist (`api-go/internal/workspaceops/recall_bounded_test.go:21`, `memory_recall.go`); no fingerprint captured at verification approval and revalidated at promotion was established. Distinct from N6 writer fencing.

**Contract:** At approval, persist fingerprint over the exact evidence set/revisions/anchors; at promote, re-read under transaction and compare. Mismatch refuses transition with `re_propose` and current fingerprint, one audit event; no evidence content returned unless authorized. Place check in `memory_verify.go` and promote transition in `memory_propose.go`/govstore transaction.

**Compatibility:** **OWNER DECISION.** Promotion can now refuse previously successful approvals. Recommend enforce for new approvals only first; legacy approvals without fingerprint receive explicit re-verification path, never silently treated as fresh.

**Acceptance:** Evidence mutation between approve/promote refuses with one audit and drift details; unchanged evidence promotes as before; concurrent writer race serializes. Go gate. Budget gate not owed (small fingerprint metadata); measure DB growth/transaction latency.

### WS-N22 — Content-level proposal dedup (S, Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.2. **Status:** Partly. Proposal dedupe/conflict handling already exists (`api-go/internal/workspaceops/memory_dedupe.go`, `memory_propose.go:319-321,497-528`), including corroboration/possible duplicate signaling. Exact same normalized content+principal collapse with `repeats` count and distinct-principal quorum was not verified; current semantics may intentionally retain rows.

**Contract:** Normalize content deterministically and key proposal by `(workspace, principal, normalized content)`; identical same-principal proposal returns same proposal and increments repeat count atomically; other principals remain separate and count once each toward quorum. Do not auto-promote based on repeats. Integrate with existing dedupe review rather than replacing conflict detection.

**Compatibility:** **OWNER DECISION.** Returning existing proposal instead of new ID changes writes/idempotency. Recommend opt-in idempotency mode for new clients first; preserve current behavior for existing `remember` requests until migration.

**Acceptance:** duplicate same-principal fact is one proposal with repeats=2; self-repeat does not reach quorum; two principals count two but each evidence/approval requirement remains. Go gate. Budget gate not owed if counter stored on proposal; measure row/index increase and keep updates transactional.

### WS-N23 — Typed write outcomes and refusal vocabulary (M, Go+Rust)

**Source:** `research-2026-10-03b/REPORT.md` §3.2. **Status:** Partly. `remember` has outcome strings such as `created` and `corroborated` (`api-go/internal/workspaceops/memory_propose.go:178`, `memory_dedupe.go:57`); invalid input/conflict errors exist. Full closed union (`updated|already_exists|conflict|stale_revision|locked|refused`) and stable mapping (409/423) are not established.

**Contract:** Define closed mutation outcome enum and stable JSON keys; every mutation returns exactly one outcome or typed refusal, never inferred success. Stale revision includes current checksum/revision for rebase; lock returns 423; conflict 409. Map Go domain error to existing HTTP/MCP transport; if Rust caller exists, mirror generated contract and exhaustive match. Keep audit semantics and secret redaction.

**Compatibility:** **OWNER DECISION.** Existing clients may branch on current strings/status. Recommend additive `outcome_v2`/stable error code while preserving legacy fields, then deprecate after adapter coverage; never change success to error silently.

**Acceptance:** exhaustive table test covers each union arm; stale-revision refusal includes checksum; locked is 423 not 500; unknown future arm cannot be treated success. Go gate and Rust gate if bridge type added. Budget gate not owed (small response fields).

### WS-N24 — Recall observability (S, Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.2. **Status:** Partly. Recall returns selected memories and scope/freshness metadata (`api-go/internal/workspaceops/memory_recall.go:499-578`, `memory_render.go:148`); durable event naming delivered and suppressed IDs was not found.

**Contract:** Each recall emits bounded run-transcript event with delivered entry IDs and suppressed IDs/reasons (echo, scope, policy, budget), never suppressed content. Record only after final output selection/budgeting; bind to authenticated run/session and existing transcript retention. Existing `recall` response remains unchanged; internal observability event goes through session ledger/store.

**Compatibility:** No client-visible default change. **OWNER DECISION** on transcript retention/visibility: recommend event metadata-only, same retention class as session event, disabled when session capture is disabled.

**Acceptance:** Run answers which IDs were delivered/suppressed without prompt replay; exact reasons enumerated; event has no content/secrets; failed recall emits no success event. Go gate. Budget gate owed only if event retention materially grows store; measure per-event bytes and use existing bounded retention.

## Pipelines — report 2026-10-03b §3.3

### WS-N25 — Verified selection for repair candidates (M, Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.3. **Status:** Not implemented as a repair-candidate pipeline found. Verification and evidence recording exist (`api-go/internal/workspaceops/verification.go`, `verification_outcomes.go`), but no N-candidate generation/reranking flow tied to stored verification evidence was identified.

**Contract:** Existing goal/run system records N candidate patches, runs deterministic verification independently, then selects by verification result using fixed ordering. Model cannot rank its own output. Candidate with verification unavailable is `unverified`, below every verified candidate; retain per-run cost/resolution evidence. Use existing goal runtime and run/evidence APIs; do not add a new MCP tool.

**Compatibility:** **OWNER DECISION.** Automatically choosing and applying a patch would alter user control. Recommend selection-only advisory output; never apply/merge; explicit user chooses candidate.

**Acceptance:** Selection reproducible from persisted evidence; unverified sorts below verified; unavailable verification never counts as pass; cost/resolution persisted per run. Go gate and Rust gate if goal runtime changes. Budget gate owed if multiple candidate processes run; serialize or cap concurrency, then measure process-tree RSS.

### WS-N26 — Pipeline run verdict vocabulary (M, Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.3. **Status:** Partly. Existing run/outcome records distinguish execution/result concepts, but unified `clean|incomplete|failed` plus `infra_failure{reason,tier}` contract not found (`workspaceops/outcomes.go`, `verification_outcomes.go`).

**Contract:** Every pipeline run has one verdict: clean (complete and successful), incomplete (some inputs not assessed), failed (execution produced failure/no valid output); optional post-hoc `infra_failure` with reason and tier environment/ambiguous never alters denominator. Separate process exit code/log status from classification. Apply to current run/eval result schema, no new MCP tool.

**Compatibility:** **OWNER DECISION.** Renaming states affects clients and saved results. Recommend add canonical `verdict_v2` while retaining legacy status; preserve raw exit code and denominator.

**Acceptance:** no-output runner is failed; unreadable input incomplete; only clean contributes success headline; ambiguous never aggregates into environment; classifier does not mutate outcome denominator. Go gate; eval corpus gate (xmustard-eval package tests). Budget gate not owed unless logs/schema persistence materially expands; bounded event only.

## Multi-agent — report 2026-10-03b §3.4

### WS-N27 — Skip-is-not-approve (S, Go+Rust)

**Source:** `research-2026-10-03b/REPORT.md` §3.4. **Status:** Partly. Memory verification quorum and non-self-approval are enforced (`api-go/internal/workspaceops/memory_verify.go`, `govstore` lifecycle); explicit “skipped/unreachable -> unverified” state across every verification gate is not verified.

**Contract:** Every required verification step returns pass/fail/unverified; skip, timeout, missing evidence or unreachable quorum cannot transition to promoted/approved. Enforce at final governance/merge gate, record audit event and preserve pending state. Keep human final merge authority; no model vote substitutes.

**Compatibility:** **OWNER DECISION.** Existing clients may treat skipped as success/empty. Recommend preserve old outputs but change gate to fail closed immediately for new approval transitions; migration reports existing ambiguous states for review.

**Acceptance:** Quorum step timeout yields unverified plus audit; no code path from unverified to promoted; explicit pass still promotes under existing policy. Go and Rust gates as applicable. Budget gate owed if verifier fanout/process count changes; prefer bounded sequential work, measure.

## Runtime — report 2026-10-03b §3.5

### WS-N28 — Workspace lint and dependency policy (S, Rust)

**Source:** `research-2026-10-03b/REPORT.md` §3.5. **Status:** Implemented (2026-12-07, `fix/w2-rust-small`; OQ-N28 default). `rust-core/Cargo.toml` declares `[workspace.lints.clippy]` with `exhaustive_enums` and `exhaustive_structs` at `warn` (single-crate workspace, root package `[lints] workspace = true`). The lints are clippy lints, so they must live under `[workspace.lints.clippy]`: as bare names in `[lints.rust]` rustc 1.100 accepts them only as deprecated no-effect aliases, which was verified before choosing the table. At the revision they landed the tree reports 64 enum + 238 struct warnings, so the pair stays `warn` per OQ-N28 and `cargo clippy` still passes; the existing tree is not cleaned up here. `rust-core/DEPENDENCY_POLICY.md` states the necessity, footprint, optionality/feature-gating, maintenance/licence and security criteria, a review policy rather than an automatic deny, and records that no Dependabot/`cargo deny` gate exists. `rust-core/tests/lint_policy.rs` proves the enforcement: a standalone fixture crate with the same table warns once each on an exhaustive enum and struct and stays quiet on the `#[non_exhaustive]` counterparts, and a third test reads the real manifest and fails if the pair is removed or raised to `deny`. Negative control: removing the fixture's table makes the two clippy tests fail.

**Contract:** Set workspace clippy `exhaustive_enums` and `exhaustive_structs` to warn where supported; add `DEPENDENCY_POLICY.md` stating necessity, footprint, optionality/feature-gating review criteria. No runtime API change; new non-optional dependency requires written review rationale, not an automatic compile-time rejection.

**Compatibility:** No default runtime behavior change; lint warnings affect contributors/CI. Recommend gradual lint cleanup, warnings first as proposal says, not deny.

**Acceptance:** Add test/fixture enum variant demonstrates warning at exhaustive match; docs policy covers every criterion; cargo clippy reports expected warnings without raising gate thresholds. Rust gate. Budget gate not owed (build-only policy); dependency additions still require measured process/memory impact.

### WS-N29 — MCP schema generated from Rust types (M, Rust)

**Source:** `research-2026-10-03b/REPORT.md` §3.5. **Status:** Implemented (2026-12-07, this branch). The one typed source is the Go tool table in `api-go/internal/mcpserver` (`Tool`, `Arg`, one `tool_<name>.go` per tool); a build-time generator (`api-go/internal/mcpschema`, `go generate ./api-go/internal/mcpserver`) records the whole published contract (`internal/mcpschema/testdata/tools_contract.json`) and a test proves it cannot drift. Rust core stays the semantic backend (OQ-N29).

**Contract:** Single typed source per tool generates JSON schema and Go/stdio/HTTP published contract plus canonical round-trip fixture. Must preserve existing nine-tool list and exact `CAPS`; generation is build-time, not runtime reflection/server dependency. Prove schemas cannot drift through regeneration/diff check. Integration boundary: MCP schema registry/Go tool definitions and Rust protocol types; do not force engine ownership into Rust solely to generate schemas.

**Compatibility:** **OWNER DECISION.** Replacing schemas can change argument requiredness, descriptions, outputs, tool-list bytes. Recommend generated output initially byte-identical to current Go schemas; no client-visible changes in migration PR.

**Acceptance:** Regeneration produces no diff; deliberate type change requires generated schema update; round-trip validates published schema against tool type; nine-tool/caps checks pass. Go gate, Rust gate, Pi adapter check if schemas consumed there. Budget gate not owed if build-time only; tool-list byte cap must remain unchanged.

**Record (2026-12-07, OQ-N29 default: generate Go-compatible output at build time; no runtime SDK/tool expansion).** What shipped, all in `api-go` (no Rust change, so the Rust gate and budget gate are not owed):

- **One typed source, generated contract.** `internal/mcpserver` stays the typed source (`Tool`/`Arg` and the nine `tool_<name>.go` files). `internal/mcpschema` (`contract.go`, `gen/main.go`) renders `mcpserver.PublishedTools` for both schema profiles and both protocol versions into `testdata/tools_contract.json` (9 tools × 2 profiles × 2 versions = 36 entries). Regenerate with `cd api-go && go generate ./internal/mcpserver` (or `go run ./internal/mcpschema/gen -write`, which resolves the checked-in path from the package source); `-check` exits 1 naming a drift, and is what a pre-commit diff uses. Generation is build-time only: `mcpserver` does not import `mcpschema`, nothing is reflected at runtime, and the Rust core is untouched.
- **Byte-identical to current output.** The generated file is the same entries `tools/list` already served: the 2025-06-18 slices of its `lean` and `full` profiles are `reflect.DeepEqual`-equal to the existing `testdata/tools_list.json` and `tools_list_full.json` goldens (asserted in a test), so no client-visible change, no schema bytes moved, and the nine-tool list and every `tools_list_budget.json` cap are unchanged.
- **Drift check that bites.** `TestContractIsGenerated` regenerates in memory and byte-compares to the checked-in file, naming the first differing line; `TestDeliberateTypeChangeChangesThePublishedEntry` proves generation reads the typed fields (raising `impact.max_depth`'s bound changes its published entry) so the guard is not vacuous. `TestPublishedSchemaRoundTripsTheToolType` is the round trip: for every entry it validates the published `inputSchema` against the typed tool — every `Args` property under lean, every `Args`+`Advanced` property under full, with type, bounds, `maxLength`, enum and required matching, a closed object, and no property the typed tool does not take.
- **Where the boundary sits.** The surface (Go tool table, `mcpserver`) owns the contract; `mcpschema` is a build-time recorder/checker at that boundary and does not leak into `cmd/xmustard-api` or the shims. The two latest-version goldens remain the slice `integrations/pi` and the stdio/HTTP transports publish, so the Pi mirror test is unaffected.
- *Checks.* `cd api-go && gofmt -l .` (clean), `go vet ./...`, `go build ./...`, `go test ./...` and `cd rust-core && cargo fmt --check && cargo clippy --all-targets && cargo test` on the Linux build box; `cd integrations/pi && npm ci && npm run check` because `tools.ts` mirrors the goldens the contract pins. The nine-tool and byte-cap tests (`TestToolsListIsSharpSurface`, `TestToolsListStaysWithinByteCaps`) are part of the Go test run.
- *Follow-up (not this row).* The two latest-version goldens and the full contract are three files that must move together; a future cleanup could have the goldens read the contract's latest-version slice directly rather than regenerating both, but that is a change to `integrations/pi`'s fixture path and is out of scope here.

## Evaluation — report 2026-10-03b §3.6

### WS-N30 — Context retrieval evaluation lane (M, Rust+Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.6. **Status:** Partly. Retrieval and memory evaluation tooling exist (`api-go/cmd/xmustard-eval`, `scripts/bench`); a four-granularity gold metric lane with AUC-Coverage/Redundancy and `ground_truth_mode` was not verified.

**Contract:** Evaluation rows record ground-truth mode and granularity `{file,symbol,span,EditLoc}`; score byte-measured spans, AUC-Coverage, Redundancy for engine and memory; normalize trajectories agent-independently. Separate headline per lane; no self-referential single score. Implement in eval task schema/runner and bench reports, not production MCP surface.

**Compatibility:** **OWNER DECISION.** Metrics change published benchmark comparability. Recommend version the eval schema/report and preserve historic results with original method labels; do not silently recompute or compare unlike datasets.

**Acceptance:** schema validation requires both fields; fixtures cover all granularities, redactions and memory lane; metrics match hand-calculated gold and are not circular. Go eval tests and `make bench-test`; retrieval gate owed for changed retrieval scoring. Budget gate not owed unless eval process count/memory moves; benchmark runner itself measured separately.

### WS-N31 — Benchmark-version pinning and decontamination (S, Go)

**Source:** `research-2026-10-03b/REPORT.md` §3.6. **Status:** Not implemented as proposal found. Eval tasks/results exist but mandatory dataset version/commit/window fields and stale refusal were not confirmed (`api-go/cmd/xmustard-eval`, `eval/tasks`).

**Contract:** Every stored/published benchmark result includes dataset name/version/commit, benchmark code version, decontamination window and contamination check status. Missing version is refusal for new result; stale dataset labeled stale, outside-window result flagged not silently compared. Preserve original result, no retroactive rewriting.

**Compatibility:** **OWNER DECISION.** Existing unversioned records cannot satisfy schema. Recommend legacy records retained as `unversioned/unknown`, excluded from direct comparisons; require metadata for all new records.

**Acceptance:** unversioned new LongMemEval result refused; old result remains readable with unknown status; stale LoCoMo labeled by date; outside-window flagged. Go eval gate and `make bench-test`. Budget gate not owed (metadata only).

## Documentation and registry — report 2026-10-03b §3.7

### WS-N32 — Peer registry liveness fields (S, docs)

**Source:** `research-2026-10-03b/REPORT.md` §3.7. **Status:** Not implemented as proposal; current `docs/research/RESEARCH_INDEX.md` is a narrative snapshot headed June 2026, not a structured peer registry with liveness fields.

**Contract:** Add registry rows with canonical source URL, verification method/date, `source_present`, `superseded_by`, `last_commit_date`; refresh on a bounded human/CI schedule, not a resident watcher. Record redirects as canonical URL changes with evidence. Keep registry distinct from opinion/benchmark claims.

**Compatibility:** None (docs/internal process only). New row fields should be optional for historical references until checked; do not invent status.

**Acceptance:** letta retired repo points to letta-code with `source_present:false`; fixture/check records 301 canonical URL; every entry has verification source/date. Docs review/check script if added; no code gate. Budget gate not owed; scheduled check is external/on-demand only, no polling loop.

### WS-N33 — Refresh `docs/research/RESEARCH_INDEX.md` (S, docs)

**Source:** `research-2026-10-03b/REPORT.md` §3.7. **Status:** Not implemented/currently stale. The file says “Research Index (June 2026)” and acknowledges training-knowledge input (`docs/research/RESEARCH_INDEX.md:1-10`).

**Contract:** Date the index and replace unsupported stale summary with verified entries for every project in both 2026-10-03 reports; each entry names verification method (clone/API/docs) and last activity date. Include ContextBench, SWE-ContextBench, LongMemEval-V2, SWE-rebench as cited. Mark unknown where unverified; do not turn leaderboard data into product proof.

**Compatibility:** None to runtime defaults. Docs-only, citations must retain attribution/licensing distinctions.

**Acceptance:** scripted/manual cross-check ensures all cited projects appear once and each has verification method/date; report citations link to appropriate source. Docs review, no builds/tests. `bench-gate` not owed.

## WS-N34 — indexed Jev intent lane

**Source:** `docs/plans/2026-10-23-jev-semantic-lane.md` §3, “WS-N34 — indexed Jev intent lane” (source row explicitly defines N34+; implementation is on `jev-n34` branch). **Status:** Implemented (2026-12-07, OQ-N34 default off): the Rust lane (seven-lane RRF at weight 0.5, indexed candidate funnel, bounded/masked excerpts, source-hash and generation invalidation, stable ties, `semantic_stale`/`semantic_unavailable`/`semantic_budget`) is reachable in the shipped binary through an operator-selected recorded fixture (`--intent-fixture`/`--intent-question`), a wall-clock provider bound, and the Go-owned switch, egress notice, credential and fixture guard; the retrieval gate passed over this change. No network transport ships. See the implementation record below.

**Contract:** Existing `search` only; typed query/config, bounded index-backed area/file/symbol candidates, validated bounded excerpts, semantic probability/provenance and degradation; never discover candidates by walking live tree or send secrets. Go owns config/auth/redaction/notice; Rust owns index/candidates/rank. Provider timeout/invalid output/missing key/stale index fall back to deterministic hits with explicit degradation and zero network where disabled. Follow N34 doc §3 for full request/fixture/cursor/cache policy.

**Compatibility:** **OWNER DECISION** for any default enablement or lane weighting. Proposed default is off; keep current search results/schema unless opt-in, no key/notice => no remote call.

**Acceptance:** recorded fixture finds paraphrase absent identifiers only when enabled; offline/missing-key/stale/timeout/invalid probability preserve deterministic hits; hash invalidation, secret-path exclusion, stable RRF/cursor/ties, candidate caps, no tree enumeration, no test network; retrieval gold has no regressions. Rust and Go gates; retrieval gate required; budget gate owed for network/process/memory changes, with Linux RSS/process tree and per-call cost measured before claims.

**Implementation record (2026-12-07).** Go: `workspaceops/semantic_intent.go` resolves the
switch (`XMUSTARD_ENGINE_SEMANTIC_ENABLED`), provider (`fixture`/`typesafe`), fixture path,
question id and key (`TYPESAFE_API_KEY`) from the environment only, refuses a fixture inside
the workspace or a recording that does not answer the question or carries an out-of-range
probability, records/reads the versioned egress notice (`semantic-notice.json`, 0600), signs
the semantic settings into the cursor's ranking key, and adds `semantic_unavailable` to a held
intent answer; `cmd/xmustard-ops/semantic.go` is the `status|enable|disable` operator command.
Rust: `intent::DeadlineProvider` bounds a query's provider calls and reports `Timeout`; the
CLI builds the fixture provider from `--intent-fixture`/`--intent-question` (the question text
is the query) and no longer passes `intent_provider: None` unconditionally. Every disabled/
error path preserves the deterministic hits with `semantic_unavailable` and makes no call; a
`typesafe` provider never calls even with a key (no transport ships). Tests: Rust
`tests/intent_cli.rs` (paraphrase found only when enabled, missing/invalid fixture and a
non-matching recording held, unconfigured `mode=intent` equals hybrid) plus the
`DeadlineProvider` unit tests; Go `semantic_intent_test.go` (every held path, in-repo fixture,
cursor binding, notice), route tests (`TestSearchIntentIsHeldByDefault`,
`TestSearchIntentSendsTheOperatorFixture`) and the ops command test. `make bench-retrieval`
passed with the baseline gold unchanged (no regressions; see the run in the session record).
Budget: the lane adds no resident process, model or vector allocation and sends nothing over
the network in this build, so per-call cost is one bounded fixture read (<= 4 MiB, parsed
once per search) and no new child; the Linux release RSS lines (`make check-rss-lines`: the
5,000-file build's 25 MiB and the 100k-symbol resident's 15 MiB) passed unchanged over this
change, and `bench-gate` is not owed (no new resident or child process). No paid provider is
called, so there is no per-call provider cost to report in this build; a future transport
must record reported usage before any cost claim.

## Respect the reports’ constraints

Do not adopt the rejected ideas in `research-2026-10-03/REPORT.md` §4 or `research-2026-10-03b/REPORT.md` §4: no hosted-only semantic architecture, unsafe prompt/parameter logging, automatic confirmation/merge, 41-tool MCP surface, full-repo single-process memory footprint, unverified governance status enums, default-scope fallback, unbounded distance-score inversion, vendored SDK patches, machine-sized opt-out budgets, dormant Agentless-as-system, static-leaderboard claims, AutoGen write-without-verification, goose footprint claims, or training-knowledge research summaries as evidence. Use attribution lists in each report §5 to update `NOTICE`/README when an implementation actually adopts a design; cite references only, copy no code/prompts/fixtures. Licensing/provenance remains per report, including design-only and noncommercial/AGPL/CC-BY cases.

## Owner decisions

- **OQ-N1:** N1 wire contract: should accounting remain internal first, or add negotiated serialized envelope metrics? Default internal-only; do not add fields or change truncation defaults. **Decided 2026-12-06: plan default accepted.**
- **OQ-N2:** N2 freshness enum compatibility: version/negotiation for `regressed` versus legacy `diverged`. Default preserve old field and add versioned status. **Decided 2026-12-06: plan default accepted** — `status` keeps `current|behind|diverged|unknown` (a rollback serializes as `diverged`) and `status_v2` adds `regressed`.
- **OQ-N3:** N3 impact null and unmapped-file shape/schema cap. Default additive list; version nullable count change. **Decided 2026-12-06: plan default accepted.**
- **OQ-N4:** N4 one identity function vs shared encoding primitive with separate review/memory wrappers; migration/alias policy. Default primitive plus domain wrappers and dual-read. **Decided 2026-12-06: plan default accepted.**
- **OQ-N5:** N5 cache invalidation policy for unverifiable legacy artifacts. Default rebuild only unverifiable/incompatible caches and report it. **Decided 2026-12-06: plan default accepted.**
- **OQ-N6:** N6 lease holder liveness proof mechanism and process identity portability. Default DB transaction/fencing token; no wall-clock lease expiry alone. **Decided 2026-12-06: plan default accepted.**
- **OQ-N7:** N7 echo discount values, history window and enablement. Default opt-in until retrieval gate. **Decided 2026-12-06: plan default accepted.**
- **OQ-N8:** N8 when legacy omitted `visibility` ceases to mean workspace scope; how cross-workspace applicability is represented. Default preserve existing write behavior. **Decided 2026-12-06: plan default accepted.**
- **OQ-N9:** N9 which new filter operators/metrics ship first. Default closed enums and 4xx for unknown. **Decided 2026-12-06: plan default accepted.**
- **OQ-N10:** N10 terminal `incomplete` versus `clean` plus `not_reviewed`. Default add `incomplete` in versioned verdict; never call incomplete clean. **Decided 2026-12-06: plan default accepted.**
- **OQ-N11:** N11 retry attempt cap/backoff and which failure classes are transient. Default one bounded retry only for explicit transient classes, with cancellation and backoff. **Decided 2026-12-06: plan default accepted.**
- **OQ-N12:** N12 rule-pack ownership, versioning/distribution and supported languages. Default opt-in local/admin packs, no executable rules. **Decided 2026-12-06: plan default accepted.**
- **OQ-N13:** N13 delegation identity/token issuance and capability scope. Default separate principal; no approval inheritance. **Decided 2026-12-06: plan default accepted.**
- **OQ-N14:** N14 ownership edges and parent abort semantics for already-running children. Default opt-in for explicitly owned tasks. **Decided 2026-12-06: plan default accepted.**
- **OQ-N15:** N15 adapter paths that promise compaction and explicit no-compaction semantics. Default require policy only for newly registered compacting paths. **Decided 2026-12-06: plan default accepted.**
- **OQ-N16:** N16 user matcher syntax/invalid-config handling. Default compile user-defined matchers at registration; preserve built-ins. **Decided 2026-12-06: plan default accepted.**
- **OQ-N17:** N17 measured target serialization path and Linux heap proof method. Default no refactor until retained-memory regression is reproduced. **Decided 2026-12-06: plan default accepted.**
- **OQ-N18:** N18 gold subset provenance and `exact|lower_bound` calibration threshold. Default opt-in, lower_bound unless completeness proven. **Decided 2026-12-06: plan default accepted.**
- **OQ-N19:** N19 SCIP import timing relative to WS-46 and N2 freshness. Default boundary import after WS-46 input/version validation, opt-in. **Decided 2026-12-06: plan default accepted.**
- **OQ-N20:** N20 provenance vocabulary and nullable count schema. Default additive provenance, unknown not zero in versioned API. **Decided 2026-12-06: plan default accepted.**
- **OQ-N21:** N21 interaction with N6 fencing and legacy approvals. Default both mechanisms address separate races; fingerprint new approvals, explicit reverify legacy. **Decided 2026-12-06: plan default accepted.**
- **OQ-N22:** N22 normalized content definition and same-principal idempotency rollout. Default opt-in first; no quorum contribution from repeats. **Decided 2026-12-06: plan default accepted.**
- **OQ-N23:** N23 exact union, status mapping and transition from current `corroborated` outcome. Default additive typed code while preserving old fields. **Decided 2026-12-06: plan default accepted.**
- **OQ-N24:** N24 transcript event retention/access policy. Default IDs/reasons only under existing session retention; no content. **Decided 2026-12-06: plan default accepted.**
- **OQ-N25:** N25 candidate count/concurrency and whether selection can ever apply patches. Default selection-only, bounded, human chooses. **Decided 2026-12-06: plan default accepted.**
- **OQ-N26:** N26 naming alignment with SWE-bench versus local `clean|incomplete|failed`. Default local vocabulary plus separate infra classification, versioned. **Decided 2026-12-06: plan default accepted.**
- **OQ-N27:** N27 audit/event semantics for skipped or timed-out quorum. Default unverified and never promoted. **Decided 2026-12-06: plan default accepted.**
- **OQ-N28:** N28 supported compiler/clippy version for requested lints and dependency-policy enforcement. Default warn, policy review rather than automated deny. **Decided 2026-12-06: plan default accepted.**
- **OQ-N29:** N29 schema source ownership across Go MCP surface and Rust core. Default generate Go-compatible output at build time; no runtime SDK/tool expansion. **Decided 2026-12-06: plan default accepted.**
- **OQ-N30:** N30 adopt-and-cite ContextBench gold vs maintain vendor-neutral gold. Default methodology-inspired own/versioned gold and cite ContextBench as reference, not proof. **Decided 2026-12-06: plan default accepted.**
- **OQ-N31:** N31 decontamination window and dataset freshness definition. Default unknown/flag unless documented, never silently compare. **Decided 2026-12-06: plan default accepted.**
- **OQ-N32:** N32 verification cadence and authority to mark peer absent/superseded. Default bounded manual/CI refresh, cite evidence. **Decided 2026-12-06: plan default accepted.**
- **OQ-N33:** N33 research index scope and evidence bar for all report projects. Default enumerate all citations, mark unverified rather than infer. **Decided 2026-12-06: plan default accepted.**
- **OQ-N34:** N34 semantic provider, notice, budgets and RRF lane weighting. Default off, fixture-only tests, no network without explicit opt-in and notice. **Decided 2026-12-06: plan default accepted.**

## Suggested implementation order

Order assumes required owner decisions are resolved before breaking contracts; on 2026-12-06 every OQ-N1..OQ-N34 above was decided by accepting the plan default, so none of them blocks its brief. Group into briefs of 3–5 rows; keep independent doc-only rows separate where appropriate.

1. **Brief A (N5, N16, N28, N33):** version/cache guardrails, compile-once matchers, lint/dependency policy, refresh research index; non-breaking first.
2. **Brief B (N1, N20, N24, N31):** byte accounting, truthful index status, recall metadata events and benchmark provenance; additive/internal contracts first.
3. **Brief C (N3, N10, N11, N26):** impact epistemics and deterministic review/run coverage; stabilize additive fields before verdict migration.
4. **Brief D (N4, N6, N21, N23):** identity plus governance concurrency/drift/typed outcomes; coordinate transaction/schema migration.
5. **Brief E (N7, N8, N9, N22):** recall ranking, scope hardening and proposal semantics; requires compatibility decisions and eval.
6. **Brief F (N12, N18, N19, N29):** structural rules, edit-location retrieval, SCIP boundary and generated schemas; keep opt-in and measure index footprint.
7. **Brief G (N13, N14, N15, N27):** delegation, task ownership, compaction matrix and skip-is-not-approve; security/cancellation review first.
8. **Brief H (N2, N25, N30, N32):** freshness enum, repair selection, evaluation lane, peer liveness; coordinate N2 schema and benchmark evidence.
9. **Brief I (N17, N34):** retained-heap proof and optional semantic provider; N34 first requires N17 only if profiling identifies shared retained structures; both need measurements, and N34 needs retrieval/budget gates.

Suggested ordering deliberately postpones behavior flips (N2/N8/N10/N22/N26) and any provider-enabled semantic path until compatibility rollout and evidence are complete; the owner decisions they waited on were made on 2026-12-06 (plan default accepted).
