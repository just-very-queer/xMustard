# Status

xMustard v0.1.1 is out. It gives the coding agents you already use one small, local
MCP server for three jobs: seeing what changed in the repository, finding the right
code, and sharing memory that another agent has checked. This page covers what ships,
what was measured, what is still missing, and what comes next.

Updated 2026-09-28 for `v0.1.1`, cut from `feat/parity-v2` at `1c64982`. The full
change list is in the [v0.1.1 release notes](releases/v0.1.1.md); the first release's
are in the [v0.1.0 notes](releases/v0.1.0.md). Two facts were corrected on 2026-12-06
after changes merged: the Pi adapter e2e now passes 21 of 21 (`9ea53650`), and the
owner approved untracking `backend/data` (`fix/ws-26-untrack`).

## At a glance

| | |
| --- | --- |
| Release | [v0.1.1 on GitHub](https://github.com/just-very-queer/xMustard/releases/tag/v0.1.1), cut 2026-09-28. The tag-triggered release workflow builds the archives and drafts the release; the owner publishes it |
| Prebuilt archives | macOS arm64 (built on `macos-15`) and Linux x86_64 (built on `ubuntu-22.04`), each with a `.sha256` file, plus `SHA256SUMS` |
| Binaries | `xmustard-api`, `xmustard-ops`, `xmustard-core`, `xmustard-relay`, the older Go stdio shim `xmustard-mcp`, and the Claude Code plugin's `xmustard-hook` — all six ship in the v0.1.1 release archive. A `make release` from the current tree adds a seventh, `xmustard-cursor` (WS-40c, merged after v0.1.1) |
| MCP surface | Nine tools on protocol 2025-06-18 (2024-11-05 is also negotiated) |
| Clients | Any MCP client, over Streamable HTTP or the stdio relay. Claude Code has a plugin with hooks, Pi its own extension, and Codex, OpenCode and Cursor have their own adapters (Codex hooks, the OpenCode plugin and the Cursor hook client), all merged after v0.1.1; see [In progress](#in-progress) |
| Default posture | Local, no Docker. The API binds `127.0.0.1:8042` and serves the core profile |
| License | MIT, except the Apache-2.0 finding-anchoring files (linked only into `review`-tagged builds in v0.1.1; see `NOTICE`). After v0.1.1, memory anchors link them into every build, beside the Apache-2.0 Graphiti dedupe port (`api-go/internal/dedupe/minhash.go`) |
| Next | The parity gate. Development continues on `feat/parity-v2`; see [In progress](#in-progress) |

## What ships in v0.1.1

**Know what changed before you edit.** `ground` reports what changed, went stale,
broke or got blocked since the baseline, including changed signatures. Its answer fits
a budget of 6,000 characters by default. On a pi-mono clone where 60 files gained a new
leading parameter, it returned 4,550 B instead of 19,544 B and still counted all 200
contract breaks.

**Memory that someone else checked.** `remember` proposes a fact, decision or gotcha.
It is promoted only after approvals from 2 distinct principals other than its author
(the default threshold). `recall` ranks memory for the task at hand and marks an entry
stale when a file it names has changed, at every path depth (v0.1.1 fixed the even-depth
bug of v0.1.0). With no tokens minted, the API runs in open
mode: every write is labelled `self_asserted_open_mode` and is never peer-verified.

**Find code by the words inside it.** `search` fuses BM25 over function bodies, comments,
names, paths and doc sections with identifier match, trigram typo tolerance, reference
degree and proximity (RRF, K=60). Hits come back as `path:line` with snippets and
reasons. On the retrieval gate's gold fixture, 6 of 6 body-term queries now land in
the top 5, up from 0 of 6.

**Index the whole repository.** The old 800-file cap is gone. Every eligible file is
indexed up to a declared envelope (10,000 files and 100,000 symbols by default); past
it, the index is partial and says so. On a cline clone it indexed 2,660 of 2,660 files
(51,263 symbols) at a 21.8-25.0 MiB peak across the recorded runs (25.0 MiB with the
graph-segment write that v0.1.1's index build performs), and a one-file update took
140-265 ms under shared load. Fifteen tree-sitter packs cover Rust, Go, TypeScript,
TSX, JavaScript, Python, Java, C, C++, C#, Ruby, PHP, Kotlin, Swift and Bash, and
coverage is reported per language. With the resident worker on, a watcher
turns edits into incremental updates: on a 5,000-file tree an edit reached the index in
p50 424 ms on Linux and 488 ms on macOS (in-process loop), 497 ms on Linux through the
API.

**See the blast radius.** `explain` describes a file; a directory path returns an error.
`impact` walks references from a symbol, from a file (`path=`), between two symbols, or
from your current changes. For Go, TS/JS, Rust, Python and Java, a resolver adds typed symbol edges (CALLS, USES, ACCESSES,
EXTENDS, IMPLEMENTS, IMPORTS, HAS_METHOD, HAS_PROPERTY) with confidence tiers. The
`impact` tool itself walks a lexical file graph, so edges at distance 1 or more are
leads, not proof.

**Explain a failure.** `why_failed` reads a run id, a pasted log or an evidence handle
and returns the error lines and implicated files. Its outcomes show up in
`ground.recent_failed_runs`. Command mode is off by default and needs
`XMUSTARD_WHY_FAILED_COMMANDS=1` plus an admin token.

**Stay light per agent.** A client that speaks Streamable HTTP uses `/mcp` on the API
and runs no extra process. A stdio client can use `xmustard-relay`: 2,192-2,240 KiB RSS
per agent, against 13,824-13,888 KiB for the Go shim.

**Keep humans in charge of merges.** `xmustard-ops approve|reject|queue` records human
votes on pending memory. `xmustard-ops review approve|revoke` records merge
attestations bound to a reviewed diff and its base, and `review gate` checks them.
xMustard never merges.

**Reduce what Claude Code reads.** The plugin in `integrations/claude-code` replaces a
large Bash, Read, Grep, Glob or WebFetch output with its redacted reduction behind a
recovery handle, and adds index hits and human-approved memory before searches and
file reads. No hook allows, denies or rewrites a tool call, and the API starts no
process for one. Captured output from any client is redacted before it is kept, and
the output of a secret path is refused.

**Run it as a service.** `xmustard-ops setup` installs a launchd agent or systemd
socket and service with no credential in the unit; `xmustard-ops store backup|check|restore`
backs up, checks and restores the memory database, and the API checks its store at
start-up.

**Safe defaults.** The API refuses a non-loopback bind unless `XMUSTARD_AUTH=required`
with minted tokens and TLS (or `XMUSTARD_ALLOW_INSECURE_BIND=1` behind a TLS proxy).
Tokens carry roles (`admin`, `human-approver`, `indexer`, `verifier`, `proposer`,
`reader`). Search refuses secret paths, memory is redacted on ingest, and recalled
memory carries flags from an instruction-pattern scan. Argument errors come back as
tool results the agent can read, with a hint. Details: [Security](SECURITY.md).

**Connect your agent.** Any MCP client can connect over HTTP or through the relay.
`xmustard-ops mcp-config` prints the `mcpServers` entry (Codex's `config.toml` table with
`--client codex`) and never writes the token in literally. The
[README](../README.md#connect-your-agent) has recipes for Claude Code, its plugin and
Codex. Pi has its own extension in [`integrations/pi`](../integrations/pi/README.md),
and OpenCode and Cursor have their own adapters (above, merged but unreleased).

## Measured

Each number names its platform or setup, and its source. Sampled peaks are
single-machine results, not universal ceilings.

| What | Result | Platform | Source |
| --- | --- | --- | --- |
| Budget gate v2, CI suite, v0.1.1 release tree | Summed ps-RSS, the gate metric then: 66.6 MiB (frozen v1 workload, stdio shim) and 60.8 MiB (2 agents through `xmustard-relay`), both PASS; line 95.4 MiB. The same runs' summed PSS peaks, reported then as footprint: 49.3 and 46.5 MiB. Since owner decision G5.10 (2026-10-23) the gate is summed PSS, with summed ps-RSS reported beside it. v0.1.0's release commit: 70.5 and 68.8 MiB ps-RSS | Linux x86_64, release core and relay, worker off | [Gate v2 report](benchmarks/evidence/2026-09-28/release-v0.1.1-gate-v2-ci.md), [v0.1.1 notes](releases/v0.1.1.md), [v0.1.0 notes](releases/v0.1.0.md) |
| Retrieval gate | 21 of 21 checks on the v0.1.1 release tree: 12/12 gold paths and 10/10 spans in the top 5, gold-path MRR@5 1.0, 6/6 body-term queries, cold, warm and after a one-file edit | Linux x86_64 | [Release-tree log](benchmarks/evidence/2026-09-28/release-v0.1.1-checks.txt), [WS-18](benchmarks/2026-09-28-ws18-hybrid-search.md) |
| Watcher freshness, edit to index | p50 424 ms (max 447) inotify and 488 ms (max 504) FSEvents in the in-process loop; 497 ms (max 549) through the API | 5,000-file tree; Linux x86_64 and Apple M1 | [WS-15](benchmarks/2026-09-28-ws15-watcher.md) |
| Claude Code hooks under load | PreToolUse(Read) p50 4.2 ms, p95 7.5 ms; PostToolUse(Bash, 30,000 characters) p50 4.0 ms, p95 8.5 ms, 600 of 600 replaced; 0 spawns; API peak 41.7 MiB | Linux x86_64, 600 calls of each event from 4 concurrent clients | [Build plan, WS-23 record](plans/2026-09-25-parity-build-plan.md) |
| Capture redactor | Live heap at most 0.4 MiB on 16 MiB of pure secrets; raw 16 MiB captures at 31.4-33.0 MB/s against 33.3-39.3 pass-through | Linux x86_64, load 6 to 10 | [Release notes](releases/v0.1.1.md#capture-redaction) |
| Relay vs Go shim, RSS per stdio agent | 2,192-2,240 KiB vs 13,824-13,888 KiB | macOS arm64 | [WS-13](benchmarks/2026-09-26-ws13-relay-rss.md) |
| Code index, full build | cline 2,660/2,660 files at 21.8-25.0 MiB (25.0 with the graph-segment write); pi-mono 1,636/1,636 at 20.9-22.5 MiB | macOS M1 | [WS-07](benchmarks/2026-09-25-ws07-index-rss.md), [WS-14](benchmarks/2026-09-26-ws14-resident-index.md) |
| `ground` output budget | 19,544 B unbudgeted, 4,550 B at the default 6,000-character budget | pi-mono clone | [Build plan, WS-54 record](plans/2026-09-25-parity-build-plan.md) |
| `recall` over 1,000 memories | p50 28.5 ms, p95 31.0 ms; API RSS 31.5 MB after 600 recalls | Linux x86_64 | [Build plan, WS-20 record](plans/2026-09-25-parity-build-plan.md) |
| Resolver precision (CALLS edges) | Go and TS: 30 of 30 correct, recall 0.938. Python, Java, Rust: 33 of 33 correct, recall 33 of 33 (hand-listed truth on small fixtures; no rust-analyzer, pyright or jdtls run) | Small purpose-written fixtures | [WS-17](benchmarks/2026-09-26-ws17-resolver.md), [WS-39](benchmarks/2026-09-30-ws39-resolvers.md) |
| `tools/list`, lean, all nine tools | Capped at 8,845 B on protocol 2025-06-18 (the measured size at HEAD; the v0.1.1 tag's cap was 8,888 B, 119 B more than v0.1.0, for `impact`'s `path`) | Enforced by a test | [`tools_list_budget.json`](../api-go/internal/mcpserver/testdata/tools_list_budget.json) |

Checks that passed on the v0.1.1 release tree: every cargo test target and all 20 Go
packages, the `review`-tagged vet and tests, `make bench-test` (76 tests, 3 skipped),
the retrieval gate, the Pi check (45 tests) and a local `make release` for
linux-x86_64, which builds with `cargo build --release --locked`. Clippy reports 6
warnings. The log:
[release-v0.1.1-checks.txt](benchmarks/evidence/2026-09-28/release-v0.1.1-checks.txt).

What these numbers do not show:

- **Token savings and task success.** The repository records no real-model run yet.
  `xmustard-eval` can run paired arms, and gate v2's token figures are a bytes/4
  estimate, not a tokenizer count.
- **Retrieval quality on real repositories.** The gold fixture is a handcrafted
  14-file repository.
- **Resolver precision on real repositories.** The fixtures are small and were written
  for the test.
- **Parity.** This is not a parity claim. The parity-scale suite has not passed its
  95.4 MiB line, and the final parity gate arrives with WS-50.
- **Real-model evaluation.** The `parity-v1` corpus (eight tasks with hidden oracles)
  ran only with fake drivers.

## Known limits in v0.1.1

- **Not a parity claim.** The parity-scale suite (4 agents, 2 hot repositories, 4
  worktrees) has not passed its 95.4 MiB line; its 4-agent, two-repository and
  four-worktree scenarios have not been run. With the resident worker on, the 2-agent
  scenario is over the line (201-209 MiB, the worker alone at 171-185 MiB), before and
  after the watcher alike; WS-15 reads that as the worker building the legacy graph,
  which was not measured. With the worker off, WS-14 measured it at 94.0 MiB on macOS.
  On the evaluation corpus's real repositories (pi-mono, cline), the process tree
  peaked at 91.7-120.9 MiB through the stdio shim, over the line in 5, 8 and 7 of 10
  runs. The final parity gate arrives with WS-50.
- **The Pi adapter e2e passes.** The unit tests pass, and the e2e suite is 21 of 21
  (merge `9ea53650`, 2026-10-24): the adapter sends `client=pi` on its evidence posts,
  so Go applies Pi's projection profile, and the large cases seed one long-titled
  recall entry whose result pages. At the v0.1.1 cut it passed 9 of 18, because the
  nine large-result tests needed a multi-page `impact` answer that a freshly
  baselined fixture no longer produced.
- **The Claude Code plugin needs a source checkout.** Its hook client is not in the
  release archive. Index hits and syntax reports in hooks, and the watcher, need
  `XMUSTARD_CORE_WORKER=1`. A static hook client that gives up in the last ~20 ms of
  its budget on a loaded host drops an answer the daemon counted as delivered, so those
  memories are not pushed again in that context until compaction. The Codex hooks (WS-40a), the
  OpenCode plugin (WS-40b) and the Cursor hook client (WS-40c) are merged but unreleased:
  each needs a source checkout until a release carries it.
- **Redaction is pattern-based.** A secret no rule knows is kept as written, and a
  secret file read through a shell (`cat .env`) or matched by a directory search is
  checked by content only. A secret split across two output strings of one hook body
  is not joined.
- **Upgrading from v0.1.0.** The governance store moves to schema version 3, which
  v0.1.0 cannot open; back it up first (`xmustard-ops store backup`, with `--data-dir`
  for a store at the relative default). Memories promoted under v0.1.0 and anchored at
  an even path depth recorded that file as missing, so recall now flags them stale: the
  file reads as present, which drift treats as missing-to-present, so each such memory
  goes stale on its first drift check, once. Re-verifying it takes a fresh baseline. No
  migration rewrites these baselines, because a stored missing-file sentinel cannot be
  told apart from a file that really was missing.
- **`diagnostics` needs Postgres.** Without `postgres_dsn` in `<data dir>/settings.json`
  it returns "Postgres DSN is required to read diagnostics". The `XMUSTARD_PG_DSN`
  environment variable does not supply it.
- **Set an absolute data directory.** `XMUSTARD_DATA_DIR` defaults to `../backend/data`
  relative to the process working directory, release binaries included. A service
  installed by `xmustard-ops setup` gets an absolute one. The service commands
  (`setup`, `daemon`, `store`, `uninstall`) take `XMUSTARD_DATA_DIR` only when it is
  absolute, and otherwise use the platform's data directory.
- **The resident worker is opt-in.** `XMUSTARD_CORE_WORKER=1` turns it on. Without it,
  each call starts a one-shot `xmustard-core` and nothing is watched. After the worker's
  2-minute idle exit, nothing is watched until the next call. Each refresh batch still
  scans the tracked files (16-23 ms at 5,000 files, 114-153 ms at 50,000).
- **`impact` is lexical.** Its edges come from symbol names and import lines, and a
  name shorter than 4 characters makes no edge.
- **`search` in pattern mode needs `ast-grep` on `PATH`.** Without it, `mode=pattern`
  answers engine `"none"` with no matches and no error, the same as a pattern that
  matches nothing.
- **First ground while xMustard is busy.** The memory governor can refuse the first
  auto-registration baseline. That ground then reports no baseline, and a later one
  builds it.
- **Platforms.** Prebuilt archives cover macOS arm64 and Linux x86_64 only. macOS
  binaries carry only an ad-hoc signature, so a browser download needs
  `xattr -d com.apple.quarantine xmustard-*`. The Linux archive is built on Ubuntu
  22.04, so its Rust binaries need glibc 2.35 at most; the exact floor was not measured.
  The service needs launchd or systemd.
- **Service.** launchd has no socket activation for the cgo-free API, so the macOS
  agent refuses connections while it restarts. A hung daemon is not detected (no
  watchdog). `store restore` is offline: it stops the daemon. Under systemd,
  `daemon status` starts the daemon. The real-launchd integration test was not run.
- **Homebrew.** The in-repo formula pins v0.1.1 (the prebuilt archive on macOS arm64,
  a source build elsewhere), moved by `packaging/homebrew/bump.sh`. There is no
  tap yet.
- **One Rust memory line is close.** Before WS-FIX-06, the debug-build index-build
  and resident-service RSS tests failed now and then under load on the shared build
  box; WS-FIX-06 gave debug builds their own RSS bounds, and every recorded full run
  since has passed. The release-profile resident line is the close one (+12.9 to
  +13.4 MiB against +15 MiB). In v0.1.1 `make check-backend` runs only the debug
  profile; since WS-35 it also runs both release lines (`make check-rss-lines`).
  The resident-graph test is ignored off Linux, the reference platform.
- **Checks, not guarantees.** The injection scan matches known instruction patterns,
  so a paraphrase passes. Merge attestations are records; they block a merge only where
  a hook or CI check runs `xmustard-ops review gate`.
- **Tracked runtime data.** Files under `backend/data` were tracked through v0.1.1;
  `.gitignore` ignored the directory. The owner approved untracking the 80 files on
  2026-12-06, and branch `fix/ws-26-untrack` does it (commit `eaa0c43e`).

## In progress

As of 2026-10-24. Workstream numbers refer to the
[parity build plan](plans/2026-09-25-parity-build-plan.md). Each row names the commit
that landed it: the merge that brought its branch onto the parity line, or the
first-parent commit itself where the branch was fast-forwarded.
`scripts/check-status-merges.py` compares this section against that history and is one
step of `make check-backend`.

**Merged into `feat/parity-v2` after the v0.1.1 cut**

- **WS-35** (`09d2a1f`): impact v2 (tiers, risk, epistemic envelope, typed filters). `symbol=` walks
  resolved Go and TS/JS edges, `scope=` maps a Git diff to symbols, and every diff runs
  through one hardened Git policy (`gitdiff`). The index's graph segment moves to CSR
  format 2; a v0.1.1 segment is read through the legacy graph until the next
  `index update` rewrites it.
- **WS-27** (`9394ee9`): dedupe, code anchors, tiered conflicts and structured claims for memory.
  The governance store moves to schema version 4, which v0.1.1 cannot open; migration 5
  (`collection_members`, WS-29a) follows it on the tree, so HEAD knows version 5.
- **WS-28** (`3e5f242`): change-driven memory invalidation. A change (ground's working-tree changes
  and HEAD moves, the watcher's incremental batches) is looked up in the anchor index and
  only the affected path and symbol-body anchors are re-hashed; a mismatch persists
  `stale_observed` and `needs_reverify`, `ground` lists `at_risk_memories`, and a distinct
  verifier's approval clears one. `recall` gains `as_of`, `valid_only` and `seed`
  (graph-proximity ranking with bounded diversity), and `explain` and `impact` carry the
  memories anchored to what they describe. No schema change. A follow-up (2026-12-07)
  built the three deferred pieces additively: `refs_stale` on a recall entry (a dangling
  `references` relation or prose entry id, with the target's lifecycle and fuzzy candidate
  suggestions, read through a lean per-id lookup of only the ids a page references), `remember(valid_from)` to backdate a memory's interval
  start (a backdated proposal is created rather than folded into a corroboration, so the
  start is never dropped), and seeding a queryless recall from the working tree's changed
  symbol (decoded from `dirty_symbols[].symbol` and qualified by path, from the same
  working-changes read that supplies the focus paths). No schema change.
- **WS-40a** (`221f81e`): Codex hooks (`integrations/codex`). `xmustard-hook codex <Event>` posts
  ten Codex events to `/api/hooks/codex/<Event>` (`Stop` and `PreCompact` joined in
  `ws40a`), and `xmustard-ops codex-hooks
  config|status|trust` writes `hooks.json` and records trust only after the user types
  `trust` at their own terminal. Needs a source build until the next release.
- **WS-40b** (`2ad3315`): the OpenCode plugin (`integrations/opencode`), written against the 2.x
  plugin API and checked against OpenCode 2.0.1 (and, for the capabilities added on the
  second row, `b531a919` and its review rounds, on 2.4.5), with a 1.x entrypoint. It adds
  the MCP entry, reduces large tool
  results through `POST .../evidence/capture?format=opencode`, masks older results on 2.x
  and 1.x, injects the ground line into the request's system parts once per session,
  supplies the ≤2 KiB compaction snapshot in place of the model's summary, and trims
  another MCP server's verbose tool descriptions (decided against the configured server
  names, never against a namespace alone). `mcp-config --client opencode` prints
  `opencode.json`'s `mcp` object. Loaded from a source checkout.
- **WS-CQ-01** (`4ca0cc7`): one route list for the API, split from `registerRoutes` into
  per-area route modules with table-driven registration.
- **WS-33** (`5235a78`): session ledger, compaction snapshot and cross-client handoff. A
  durable ledger per workspace, client, session and principal records tool calls with
  argument digests and evidence handles, files read and modified, decisions and errors;
  a 2 KB priority-tiered PreCompact snapshot is re-injected at SessionStart, and a
  handoff capsule carries one session's state to the next.
- **WS-42** (`b40475d`): repeat guard and revision-keyed result cache. A per-session guard
  keyed on (tool, canonical args, raw sha, repo revision) answers `unchanged since call X`
  for repeated reads, with exemptions for side-effecting calls; a byte-capped cache
  serves search, explain, impact and diagnostics per revision.
- **WS-36** (`51e6a06`): symbol navigation behind search, explain and impact.
  `search mode=symbol` with the name-path grammar, `include_body` sliced from disk,
  `include_info`, `depth`, `max_matches` with a refine map and an ambiguity envelope;
  explain gains a directory overview and symbol 360 context. Results run through
  per-shape output ladders (`toolbudget`) so a default answer stays small.
- **WS-31** (`e8e5c6d`): tiered memory, write policy and guidance artifacts. Served memory
  is `core` or `deferred` under a core character budget; `remember` takes `tier` and
  `op=tier`, and tier is a protected field, so changing it needs a human approver.
- **WS-34** (`68324ce`): session transcript store, session search and new-session
  bootstrap. Imported messages are raw-observation ledger rows with their own timestamps,
  searchable by date, agent and conversation; they never displace live sessions in the
  handoff and continuity lists.
- **WS-41** (`f426999`): command-wrapper reducer, retention classes and upstream
  references. `xmustard-core run -- <argv>` streams a child's output to the spool with a
  bounded tail, preserves its exit code and prints a projection plus a handle. Retention
  classes (hook-captured, own outputs, snapshots) get separate TTLs as shares of one
  workspace quota, and a client that already persisted the original is referenced by
  hash.
- **WS-39** (`5e8cb3a`): scope/import resolvers for Rust (use paths, impl blocks, traits),
  Python (namespace imports, MRO c3) and Java (packages, inheritance, interfaces), on the
  same confidence tiers, provenance and drop counters as the Go and TS/JS resolvers.
  Measurements in [WS-39](benchmarks/2026-09-30-ws39-resolvers.md).

**Memory and governance**

- **WS-28B** (`5885c44e`): a quoted-code anchor follows its code when the lines move above
  it. `memory_reanchor.go` re-finds each anchor's block by its own `symbol_uid` digest
  instead of by line offset, so an insertion above a quoted block does not make the
  memory stale.
- **WS-28C** (`5de6a8f0`): a per-file outline-hash cache across ground calls. A file's
  body hashes are reused while its `fileMark` is unchanged and trusted, so a ground call
  hashes only the files that moved.
- **WS-29a** (`78243675`): govstore migration 5, collection membership. `collection_members`
  records which entries a collection holds; `AddToCollection`, `ListCollectionMembers` and
  `RemoveFromCollection` answer for it, and a v4 store upgrades in place.
- **WS-29b** (`2cfb2888`): principal-derived scopes (private, dir, run and global). The scope
  comes from the writing principal and the request, never from a payload field or entry
  metadata, and the list-side filter applies it to recall and ground.
- **WS-32a** (`49b6cfa9`): consolidation work queue. Deterministic candidate preparation
  across five job kinds, source watermarks and CAS leases over the queue.
- **WS-FIX-22b** (`b94221fb`): one batched query for the owner-distinct guard on the whole
  pending queue, instead of one read per revision, behind `awaiting_me` and `ground`.

**Retrieval, search and impact**

- **WS-59a** (`4dd9164b`): the sub-task plan for WS-59 and the folds of IMP-03, CTX-05 and
  the PAR-RET-01 remainder, each assigned to exactly one sub-task. Plan text only.
- **WS-59b** (`642106b5`): `search mode=text`, a lane over a chunk's own body text, and `lang`
  as a filter for the hybrid and text lanes.
- **WS-59d** (`497a95f3`): `impact op=refs|definition|implementations`, one occurrence list per
  operation with each row's containing symbol, path, line and snippet.
- **WS-59e** (`6ada448c`): `impact` paging with `has_more` and a `next_cursor` signed over the
  wire's names, so a trimmed page's cursor resumes at the first undelivered item.
- **WS-FIX-18** (`659388f3`): a hybrid search page's `omitted` member is recounted after the
  ladder trims hits, and the `signal_flags` fixture carries a `coverage.source_identity`
  member so the rung's promise is exercised.
- **WS-FIX-19** (`ee1bea4f`): `impact` no longer answers `exact` over a truncated lookup
  (`targets_truncated`), plus four resolver precision items closed test-first.
- **WS-38a** (`ca266cc4`): the WS-38 spec deviation note — where the functional-area files and
  the orientation text actually go. Plan text only.
- **WS-38b** (`35c42d00`): functional areas. `index areas` builds seeded deterministic
  communities over the resolved CALLS/EXTENDS/IMPLEMENTS projection, with a large-graph
  mode above 10k symbols and sampled cohesion and keywords.

**Runtime and index**

- **WS-RT1** (`f8bf2d5d`): scale fixtures and pass counters. Six counters with a thread-local
  `Call` scope, attached to object results as `pass_counters`, and reported by `$/stats`.
- **WS-RT2** (`e9bc789a`): nested repositories handled explicitly. A status entry that is a
  directory is classified before any read; a resolvable Git dir becomes a `NestedRepo`,
  keyed by HEAD and its ref, rather than being read as a file.
- **WS-RT3** (`76e9891b`): identity without whole-tree buffers. `git status` and
  `git ls-files -v` stream through the index scan's record streamer into an incremental
  porcelain parser, so identity costs bounded memory at any tree size.
- **WS-RT6** (`854ad51e`): paths-only update. A refresh batch is decided from the named paths
  against the last listing's keys, with no full listing, through one decision table.
- **WS-FIX-11** (`932106d2`): refuse a group- or world-writable index directory instead of
  warning. `classify_dir` makes the one trust decision; the mask is `0o022` (write bits).
- **WS-FIX-25** (`79b0642a`): the watcher's `detail` strings are injection-scanned. The reason
  stays xMustard's own text and only the path is scrubbed, and the ARCHITECTURE index
  claim is corrected.
- **WS-FIX-27** (`815071a2`): the `index_query.rs` fixtures create their index directories
  `0700` through `tempfile::Builder`, instead of inheriting the process umask.
- **WS-FIX-30** (`660833c2`): `xmustard-ops shims [--reap]` classifies stdio shims as live,
  orphaned or runaway and reaps only the last two, revalidating identity before every
  kill; `/api/health` carries the same summary.
  (Shims are the older Go stdio helper processes; a stopped agent can leave one running.)
- **WS-HYG-01** (`15595d44`): the `tools/list` byte caps are the sizes the test reports at the
  tip, and the "provisional" wording is gone from `tools_list_budget.json`.
- **WS-HYG-02** (`8a7608fe`): formatting enforcement. The existing drift is formatted away, and
  `make check-backend` now runs `gofmt -l api-go` and `cargo fmt --check` as their own
  steps, so the same command CI runs fails on new drift.

**Adapters and configuration**

- **WS-40c-a** (`71997130`): the Cursor hook client specification — the event surface, what is
  verified, and the fail-open or fail-closed answer per event. Plan text only; the client
  and its server half are the WS-40c row below.
- **WS-44e** (`d71c7430`): Pi `tool_call` input mutation for command wrapping. With
  `XMUSTARD_PI_WRAP_BASH=1`, a `bash` call's command is rewritten in place to
  `xmustard-core run --workspace <id> -- bash -c <quoted command>` before Pi executes it;
  the knob is off by default and only `bash` is wrapped.
- **WS-CFG** (`94936f47`): the configuration spec (`docs/CONFIG.md`): one `xmustard.toml` with
  `[engine]` and `[memory]` sections, every key overridable by an environment variable,
  and `xmustard-ops config check`. Spec only; no code reads `xmustard.toml` yet.
- **WS-FIX-26** (`fa6ad052`): the Pi mirror carries the Advanced arguments the MCP server
  accepts. The extension's tool table holds `advanced` beside `args` for all nine tools and
  renders the `full` profile as well as the `lean` one.

**Fixes and flakes**

- **WS-FIX-08** (`6cda51cf`): resource reads pass the same gates a tool call passes.
  `XMUSTARD_DISABLED_TOOLS` reaches the `xmustard://memory/index` resource, `GET
  /memory/core` and the hook routes, so a disabled `recall` is refused there too.
- **WS-FIX-09** (`3483dba1`): read-only mode can no longer rotate a token into a non-expiring
  secret; `POST /api/auth/tokens/{id}/rotate` becomes a plain admin gate.
- **WS-FIX-10** (`3597a9fa`): the secret-path directory rule beats a template file name, so
  `.ssh/.env.example` is still a secret path. No production change: the guard already held;
  the row adds the assertion that pins which rule matched.
- **WS-FIX-12** (`94937cef`): issue and view ids are validated when they are created, not when
  they are read, so a create can no longer store an id no route can address.
- **WS-FIX-13** (`6fff1ce1`): path confinement and root lookup read the registry cache instead
  of parsing `workspaces.json` a second time, and a refused workspace's error propagates.
- **WS-FIX-14** (`00b7074f`): a corrupt `workspaces.json` names the file and the parse offset.
  `readJSON` wraps only the decode, so the `os.ErrNotExist` branches keep working.
- **WS-FIX-15** (`a88b75d2`): a non-deadline `roots/list` failure gets a back-off instead of
  re-asking on every call.
- **WS-FIX-15b** (`cab4c34f`): `RegisterCwdWhenRootsUnknown` registers the working directory
  while the client's roots are unknown, behind an opt-in, on the stdio shim only.
- **WS-FIX-16** (`35d9b5df`): `/api/health` reports the real `request_body_cap_bytes` for both
  the ordinary and the streaming capture paths, not one pool-capped number for both.
- **WS-FIX-17** (`53b25cbe`): `git status` runs with `-z` and porcelain v2 records are parsed at
  fixed field offsets per record kind, so a rename reports the new path and a path with a
  space is not split.
- **WS-FIX-20** (`2cbff960`): the run wrapper forwards a termination signal to the child, so a
  wrapped command sees the signal it would have seen unwrapped.
- **WS-FIX-21** (`a6d8d67c`): a cancelled `POST /index` stops waiting on the baseline lock;
  the per-store lock becomes a one-slot channel a wait can leave.
- **WS-FIX-24** (`b8df1e04`): `BuildArgs` visits arguments in sorted key order, so which bad
  argument a rejection names is a function of the arguments alone.
- **WS-FLK-01** (`f543ae17`): the 100k-symbol RSS guard settles before it reads, so the
  measurement is of the code and not of a still-rising peak.
- **WS-FLK-02** (`799d8c87`): the 5,000-file build guard's distribution is recorded; no cause
  was found, so nothing about the bound changed.
- **WS-FLK-03** (`f9a204cc`): `TestCancellationServiceableUnderPoolSaturation` waits on a
  served-body signal instead of a fixed sleep.
- **WS-FLK-04** (`acb5c619`): `TestHealthFullViewIsForOperatorsOnly` takes the heavy slot only
  around the full-view polls and releases it before the restricted ones.
- **WS-FLK-05** (`1ec5aa8a`): `TestCodexEventWithAWorkspacePin` drains the request body before
  answering, which is the flake's cause.
- **WS-FLK-06** (`e3a6d00c`): the directory-paging explain and symbol-navigation tests each run
  in a fresh process of the same test binary, so load cannot starve them.
- **WS-FLK-07** (`12f1c144`): allocation-bound tests skip their absolute bound under `-race`,
  where the detector's own allocations dominate the counter.
- **WS-FLK-08** (`246e0b59`): `memprobe` now asserts it actually sampled, so a memory guard that
  never sampled fails instead of passing.
- **WS-FLK-09** (`dd6bf303`): `TestApplyDoesNotCopyTheResult` measures the difference of two
  `Apply` calls rather than a process-wide counter.
- **WS-FLK-09b** (`87298d89`): the groundbudget first-call allocation line is made
  differential, the same shape WS-FLK-09 removed elsewhere.
- **WS-FLK-10** (`56f0ed86`): the areas determinism test strips only the time-derived
  `identity_age_ms`; every content byte is still compared.

**Landed after the `feat/parity-v2` merge window**

These workstreams reached `main` by a `Merge branch 'parity/…'` onto `main` or by
a fast-forward, so their rows cite that commit rather than an `into feat/parity-v2`
merge. The check reads them the same way; it matters to a reader because the merge
subjects differ.

- **WS-38c-b** (`c9c5a498`): execution flows. `index flows` lists a repository's entry
  points, scores them by callers over callees, and walks the retained reachability set
  from each seed, with every bound published in the answer. Its freshness envelope
  compares every result path, not only the first 50, and reports `dirty_paths_checked`,
  `dirty_paths_omitted` and `dirty_paths_complete` so a dependency past the named list's
  bound still marks the answer stale (grounding-map follow-up, 2026-12-07). PAR-SYM-09's
  truncation stats are reported in the answer (the counters and the cap that hit), not
  persisted here: the read path is read-only like `impact`, and a caller that stores the
  answer owns any persistence (WS-38c-r4-5, decided 2026-12-06). The workstream was
  fast-forwarded onto the line, so its row cites the branch tip rather than a merge.
- **WS-59c** (`8fb929c8`): `search mode=exact|regex`. The two modes read the working
  tree's bytes through the existing pread primitive and match them against the query,
  under three independent caps (reported lines, scanned bytes, elapsed time). The answer
  says what it did not scan, so a partial answer never reads as a complete one.
- **WS-RT18** (`582bb797`): the Git index reader. The source identity, change tracking
  and the index scan read `.git/index` in-process and start no Git child that loads it;
  their answers equal the Git path's. **WS-RT18b** below reads a repository whose
  `core.ignorecase` is true — what a case-insensitive volume (macOS) reports — with Git's
  own path comparison instead of refusing it.
- **WS-RT18b** (`a3ba7d2d`, then `2b76a8b1`): the Git index reader on a case-insensitive
  volume. With `core.ignorecase=true` the reader compares paths the way Git's
  `cache_name_compare` does, so the gitindex tests run and pass on macOS; an index whose
  order does not match the repository's comparator is a named refusal. Its scoped
  listings and its changes against HEAD fold directory case, equal to `git ls-files` and
  `git diff HEAD` asked with `:(icase)<dir>/`; plain `git ls-files` and
  `git diff --raw --relative HEAD`, the forms the `git` source runs, answer empty from a
  case-differing directory and so differ from it.
- **WS-44a** (`88a1894f`): the Cursor hook client's install step. `xmustard-ops
  cursor-hooks config` prints a `hooks.json` that runs `xmustard-cursor` for each routed
  Cursor event, `install` writes it to `.cursor/hooks.json` (or `~/.cursor/hooks.json`)
  and refuses a file holding hooks xMustard did not write, and `status` and `uninstall`
  check and remove it.
- **WS-FIX-20c** (`fe1d74db`): the run wrapper's signal relay. SIGHUP and SIGTERM are
  relayed whatever their origin. SIGINT and SIGQUIT are relayed when a process sent them
  or when the child is outside the wrapper's process group, so a terminal Ctrl-C, which
  the terminal already delivers to the whole foreground group, reaches the child **once**
  and a child that traps SIGINT does not run its handler twice per keystroke.
- **WS-40c** (`990a40f7`): the Cursor adapter. The daemon answers Cursor's four events
  in Cursor's schema (`/api/hooks/cursor/<event>`, one gate row each), and the Rust
  command client `xmustard-cursor` posts to it, failing open: a stopped daemon, an
  unreadable event or a repository outside the token's workspaces costs an unreduced
  tool result and never the user's tool call.
- WS-21B (pull request #53): hardening for `why_failed` command mode. The environment
  scrub has one owner in the Rust core (`rust-core/src/childenv.rs`) for every `run-*`
  subcommand, an allowed command is audited before it runs (a failed audit refuses it
  with 503), and `docs/SECURITY.md` states the enforced policy (no sandbox; the closed
  table narrows a command). See the WS-21B plan record.
- WS-59f (branch `fix/w2-ws59`): `impact op=rename|delete`, read-only refactor plans. A rename returns the
  `{path, range, old, new}` edits it would make, one per place the name occurs (an import
  line and a re-export included), each with its provenance and a snippet; a delete
  returns whether removing the symbol is safe and the references that block it, and is
  never safe when the index does not declare the symbol. A plan is labelled `unsafe`
  when its rows are not all bound edges, which today a rename's never are, because the
  index binds no reference to its declaration. xMustard never applies an edit.

**On workstream branches, not yet merged**

- WS-RT16 (the behind-index overlay): the branch is WIP and does not compile — its
  `OverlayGraph` is "still to write" — so it is not merged. Its plan section is in the
  parity plan.

**Planned**

- Wave 3, including WS-50 (the parity evaluation suite and final parity-scale gate).

## Check it yourself

```bash
make check-backend      # Go tests and build, cargo test, the release RSS lines, cargo clippy
make bench-test         # gate v2 unit tests, no binaries needed
make bench-reconcile    # the ledger's reconciliation (exits 1 while a process is projected over its design line; open)
make bench-retrieval    # retrieval gate
make bench-gate         # budget gate v2, CI suite
cd integrations/pi && npm ci && npm run check
cd integrations/opencode && npm ci && npm run check
```

After a Rust change, rebuild the release core (`make build`) or point
`XMUSTARD_CORE_BIN` at a fresh build. The Go API otherwise runs whatever
`xmustard-core` it finds first.

## Earlier status

The v0.1.0 status page, as refreshed after that release, is in Git at
`git show b994a9c:docs/STATUS.md`. The 2026-09-24 pre-release review, its baseline audit
and its evidence tables are at `git show v0.1.0:docs/STATUS.md`. The reports it cites are listed under History
in the [documentation map](README.md).
