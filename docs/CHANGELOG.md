# Changelog

Notable changes to xMustard. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.0.0/). Each tagged release also has
its own page under [releases/](releases/v0.1.1.md).

## [Unreleased]

Merged into `feat/parity-v2` after v0.1.1 and not yet released. Branches still under
review are listed in [Status](STATUS.md#in-progress).

### Added
- Deterministic review coverage (WS-N10). A review record now classifies every changed
  path itself before reading the reviewer's report: a secret path or a submodule is
  `not_reviewed(excluded)`, a blob that is missing, corrupt or not a file is
  `not_reviewed(unreadable)`, and a blob over 8 MiB is `not_reviewed(oversized)`,
  whatever the reviewer claims, so a reviewer cannot shrink the denominator or turn such a
  file into a `reviewed` one. Every record also carries a versioned `verdict_v2`
  (`xmustard.review-verdict/v2`: `clean`, `incomplete` or `failed`, with `not_reviewed[]`)
  beside the unchanged legacy `terminal_state`; it is `clean` only when every changed file
  was reviewed, and an incomplete review is never called clean. The review diff and changed
  file list are tree-to-tree diffs from the merge base, so a merge head is diffed as the
  whole change from that base and the digest does not move with `diff.diffMerges`. An
  unreadable head blob fails the sealed diff, so no record is stored rather than a clean one.
  Behind the review build tag; the new field is additive and versioned, and no existing field
  changes meaning.
- Canonical pipeline-run verdicts (WS-N26). Every recorded run outcome and every
  `xmustard-eval` run carries a versioned `verdict_v2` — `clean`, `incomplete` or
  `failed` — beside its legacy status, and an optional post-hoc
  `infra_failure{reason,tier}` whose tier is `environment` or `ambiguous`. The verdict
  is additive: it never replaces the status, the exit code or an evaluation
  denominator, and only clean eval runs contribute the success headline. An ambiguous
  infrastructure fault is reported separately and never aggregated as an environment
  one. Outcomes store their verdict in `governance.db` (migration 6); a row written
  before the column existed reads back derived, never clean-by-default. The
  `why_failed` response publishes the versioned object and the outcome list the bare
  verdict string; the eval report gains `verdicts`, `infra_failures`, a clean-run
  headline and a verdict per incomplete run. A recorded exit code is evidence the
  runner executed, so a passing command that prints nothing is clean, and an oracle
  that never ran (126, 127, or its timeout) is a failed run, not a clean non-resolve.
- Operator-configurable hook matchers (WS-N16). `XMUSTARD_HOOK_MATCHERS` takes a JSON
  array of `{"client","event","matcher"}` objects, compiled at startup into an
  immutable set (`api-go/internal/hooks/matcher.go`); the syntax is Codex's own
  (empty or `*` matches every call, a `|`-joined list of tool names is exact, anything
  else is a Go RE2 regexp). An invalid pattern refuses startup instead of matching
  every call; a call the matcher declines answers empty, so the client keeps its native
  output. Unset means every event acts on every call as before, and the built-in
  client matchers are unchanged.
- The Rust workspace lint and dependency policy (WS-N28, OQ-N28). `rust-core/Cargo.toml`
  sets `[workspace.lints.clippy]` `exhaustive_enums` and `exhaustive_structs` to `warn`,
  so a public enum or struct that is exhaustive warns when a variant or field is added,
  and `#[non_exhaustive]` is the opt-out for types expected to grow. The pair stays at
  `warn`, not `deny`: the existing tree reports 64 enum and 238 struct warnings, and
  `cargo clippy` must keep passing. `rust-core/DEPENDENCY_POLICY.md` states the
  necessity, transitive footprint, optionality/feature-gating, maintenance and
  security criteria a new dependency is reviewed against — a written rationale on the
  dependency's manifest line, not an automatic compile rejection — with the measured
  RSS and 50–100 MB process-tree lines as the budget a heavy dependency is held to.
  No runtime or wire change; `rust-core/tests/lint_policy.rs` proves both warnings
  fire on a fixture and stay quiet on `#[non_exhaustive]` types.
- The freshness envelope's versioned commit vocabulary (WS-N2, OQ-N2). `search`,
  `explain`, `impact` and `ground` carry `status_v2` beside `status` in every
  `freshness` block. `status` keeps its four words (`current`, `behind`, `diverged`,
  `unknown`) and folds the rollback case into `diverged`; `status_v2` adds `regressed`,
  which means the indexed commit is ahead of HEAD and HEAD is one of its ancestors (the
  branch moved back past the index). One `git rev-list --left-right --count` classifies
  every relation, and the relation is still cached per indexed commit and invalidated
  by a Git state change (a reset included). `xmustard://docs/tools` documents both
  fields. Additive: an exhaustive client of `status` sees no new value.
- The Cursor adapter (WS-40c, PAR-ADP-10, PAR-HAR-12). The daemon answers Cursor's
  four events — `sessionStart`, `preToolUse`, `postToolUse` and `preCompact` — in
  Cursor's own schema on `/api/hooks/cursor/<event>`, one gate row each. The command
  hook client `xmustard-cursor` (Rust, shipped in the release archive) posts the
  event and prints the answer, and `xmustard-ops cursor-hooks config|install|status|uninstall`
  writes, installs, reports and removes the `hooks.json` that Cursor loads, with an
  optional workspace pin. The install swaps the file in atomically, keeps a backup of
  the one it replaces, and refuses a file that holds hooks xMustard did not write. The client **fails
  open**: a stopped daemon, an unreadable event or a repository outside the token's
  workspaces costs an unreduced tool result and never the user's tool call. Only an
  MCP tool's result is replaced (`updated_mcp_tool_output`); a Cursor built-in tool is
  observed and left as Cursor produced it.
- Memory scopes (WS-29b, PAR-SHARE-01). A memory's scope is derived from the writing
  principal and the request, never from a payload field or entry metadata: `private` is
  served to its author and nobody else whatever roles the reader holds, `dir` inside the
  directory it was derived from, and `run` or `session` inside that key. Every listing
  surface is filtered by the same rule, not only ranked recall. Which principals may
  assert a run or session key is the operator setting `trusted_run_key_principals`
  (unset trusts nobody; an unlisted principal is refused and audited).
- Impact v2 (WS-35). `impact(symbol=)` takes a name, `Container.name`, a UID or a path
  and groups dependents by depth (1 will break, 2 likely affected, 3+ may need
  testing) with a risk level from a rule table and a completeness envelope (`exact`, or
  `lower_bound` with its causes). Go and TS/JS walk resolved symbol edges; other
  languages walk lexical edges. `from=`/`to=` traces the shortest path with each hop's
  edge kind, confidence and reason, within caps. Twelve advanced arguments, documented
  at `xmustard://docs/tools`: `direction`, `relation_types`, `min_confidence`,
  `include_tests`, `limit` and `offset` per depth, `summary_only`, `timeout_ms`, and
  `scope` with `base`, `head` and `worktree`, which maps a Git diff (unstaged, staged,
  all, compare, commit, range) to the symbols it touches, their contract breaks and
  dependents. Import cycles through a target's files are listed, and ground's coverage
  summarizes them.
- Memory review at propose time (WS-27). `remember` reports `possible_duplicates`
  (exact, near at Jaccard >= 0.9, similar at >= 0.5), `possible_conflicts` (T1 claim,
  T2 contradiction on a shared anchor, T3 path overlap; advisory), the `anchors` it
  extracted (URLs, commands, error codes, env keys, paths, config keys, identifiers
  resolved to symbols, and quoted code placed on lines) with their fan-out, and
  `suggested_supersedes`. An exact restatement of served memory is recorded as a
  corroboration, not a new entry. `remember` takes `claims` and `relations`, `recall`
  takes `subject`, `predicate` and `include_merged`, and recall boosts memories holding
  an anchor the query names. `verify duplicate_of` merges an entry into a served one on
  quorum. `XMUSTARD_MEMORY_PENDING_QUOTA` (500) and `XMUSTARD_MEMORY_ACTIVE_ENVELOPE`
  (100,000) bound pending proposals per principal and active memories per workspace.
- `make check-rss-lines`, run by `make check-backend`: the release build's heavy-slot
  and index-service RSS lines.
- Codex hooks (WS-40a, [integrations/codex](../integrations/codex/README.md)). Codex
  runs the static client for every hooked event (`xmustard-hook codex <Event>
  [--workspace <id>]`), which posts it to `POST /api/hooks/codex/<Event>`: SessionStart,
  SubagentStart, UserPromptSubmit, PreToolUse, PostToolUse, PostCompact, SubagentStop
  and SessionEnd. A large Bash or MCP output comes back as a PostToolUse
  `decision: "block"` whose reason is the redacted reduction, within Codex's
  10,000-byte spill limit and with the recovery line last; pre-tool hooks add index
  hits and approved memory, and `apply_patch` edits feed the watcher and the syntax
  delta. Answers carry only the keys Codex's output schema takes.
  `xmustard-ops codex-hooks config|status|trust` writes Codex's `hooks.json`, reports
  which events are registered and trusted (`status` exits 3 until all are), and
  records the hooks' hashes as trusted only after you type `trust` at your own
  terminal. Trust is never set automatically, and `trust` refuses inside an agent's
  shell. To install, from a source checkout:
  1. `make build` (or `make install PREFIX=$HOME/.local`), and put
     `api-go/bin/xmustard-hook` on Codex's `PATH` or note its absolute path. The v0.1.1
     archive's client and API do not serve Codex.
  2. Run the API with `XMUSTARD_CORE_WORKER=1`, register the repository
     (`xmustard-ops workspace load --root-path "$PWD"`), and once tokens exist export
     an agent token as `XMUSTARD_API_TOKEN` for Codex.
  3. `xmustard-ops codex-hooks config --hook-bin <absolute path to xmustard-hook> >
     ~/.codex/hooks.json`, or `--root "$PWD"` into `<repo>/.codex/hooks.json` to pin
     one project. `--hook-bin` must be `xmustard-hook` itself or an absolute path.
  4. Review and trust the hooks in Codex's `/hooks` view, or run
     `xmustard-ops codex-hooks trust --cwd "$PWD" --hook-bin <the same path>` in your
     own terminal and type `trust`.
- OpenCode plugin (WS-40b, [integrations/opencode](../integrations/opencode/README.md)),
  written against the OpenCode 2.x plugin API and checked against OpenCode 2.0.1, with a
  1.x entrypoint checked against the 1.18.33 source only. It adds the xMustard MCP entry
  unless the config already has one of that name. A text result above the 32 KiB target
  (shell or bash, grep, glob, list, webfetch, code mode's `execute`, other servers' MCP
  tools) is posted to `POST .../evidence/capture?format=opencode`, and the model reads
  the redacted reduction, with its recovery line last, instead. On 2.x, results older
  than 10 assistant turns are masked in each model request behind a one-line stub naming
  the handle. `read`, edits, xMustard's own tools and results with files are left alone,
  and every failure keeps OpenCode's own result. To install, from a source checkout:
  1. Run the API and register the repository (`xmustard-ops workspace load --root-path
     "$PWD"`). Once tokens exist, export an agent token as `XMUSTARD_API_TOKEN` (and
     `XMUSTARD_API_BASE` if the API is not on `http://127.0.0.1:8042`) in the
     environment OpenCode starts from.
  2. Add the plugin's directory to `opencode.json`: `"plugins":
     ["/abs/path/to/xMustard/integrations/opencode"]` on 2.x, `"plugin": [...]` on 1.x.
     OpenCode loads its `index.ts` with Bun, so nothing is built.
- `xmustard-ops mcp-config --client opencode` prints the `mcp` object of `opencode.json`
  in OpenCode 2.x's form (`mcp.servers.xmustard`, `{env:XMUSTARD_API_TOKEN}`, `oauth:
  false`; with `--transport relay`, a local entry with an argv `command`). v0.1.1
  printed the generic `mcpServers` entry.

### Changed
- The stdio relay (`xmustard-relay`) bounds every read from the daemon with
  `XMUSTARD_RELAY_READ_TIMEOUT_MS` (default 300 s) and every answer body with
  `XMUSTARD_RELAY_MAX_RESPONSE_BYTES` (default 16 MiB, the Go shim's response cap); an
  answer past either bound is a JSON-RPC error naming it rather than a hung client or a
  silently truncated reply. It validates the bearer token, the workspace pin and any
  session id the endpoint returns as header values before they can reach a request, so
  a value with a line break refuses startup instead of being pasted in. The Pi extension
  now reads `XMUSTARD_API_TOKEN`, the name every client reads, and keeps
  `XMUSTARD_TOKEN` as a fallback.
- The read freshness envelope compares every result path, not just the first 50
  (grounding-map follow-up, 2026-12-07). `dirty_paths_touching_result` used to be
  built from a 50-path prefix, so a dependency or scored candidate past it could shape
  `index flows` (and any envelope-carrying read) and never be reported as changed; an
  edit to it left the answer claiming `current`. The list is still bounded at 50
  names, and the envelope now reports `dirty_paths_checked`, `dirty_paths_omitted` and
  `dirty_paths_complete` so a shortened list is never read as the whole dirty set.
  `dirty_paths_truncated` keeps its meaning and agrees with `complete`. Callers that
  only read `dirty_paths_touching_result` are unchanged.
- Budget gate v2 gates summed PSS of the xMustard-owned tree, owner decision G5.10
  (2026-10-23). It used to gate summed ps-RSS, which counts a page that N processes
  share N times. On a THP-always `ubuntu-latest` runner, one v1-workload run read
  105.1 MiB summed ps-RSS and 79.1 MiB summed PSS. The line is unchanged at
  100,000,000 bytes (95.4 MiB), and summed ps-RSS is reported beside the gate.
  - PSS comes from `/proc/<pid>/smaps_rollup` for every owned process in every sample.
  - An owned process that exited before its probe counts its ps-RSS.
  - A live one whose PSS cannot be read makes the run INVALID.
  - macOS, which has no PSS, keeps gating summed ps-RSS.
  - The ledger's tree check stays on ps-RSS, and `--workstream` refuses a baseline that
    was gated on another metric.
- The `opencode` capture format is the plugin's flat body (`tool`, `sessionID`, `id`,
  `input`, `content`, scalar-only `metadata`, or `error`), replacing
  `{tool, sessionID, callID, args, output}`, which no client posted. Its shape payload is
  `{"content": …}` for every tool (`read` is observed only), capped at OpenCode's
  51,200-byte `tool_output.max_bytes` instead of 50,000 characters. The grep reducer
  reads OpenCode's `path:` headings, `  Line N:` rows and parenthesized truncation notes.
- `impact` refuses an argument of another form (for example `scope=` beside
  `symbol=`) instead of dropping it. `path=` still walks the lexical file graph.
- Every Git diff, including the one merge attestations digest, runs through one
  hardened policy (`rust-core/src/gitdiff.rs` and its Go copy `api-go/internal/gitdiff`):
  configuration and environment ignored and every diff option pinned. An attestation
  made in a repository that set one of the newly pinned options reads stale.
- The governance store moves to schema version 4 (`dedupe_keys`, `corroborations`),
  which v0.1.1 cannot open; back it up before upgrading. On this tree migration 5
  (`collection_members`, WS-29a) follows, so the store ends at version 5. The code index's graph segment
  moves to CSR format 2; a v0.1.1 segment is read through the legacy graph until the
  next `index update` rewrites it.
- `api-go/internal/anchor` (Apache-2.0) is now linked into every build for memory
  anchors, beside the new Apache-2.0 Graphiti port `api-go/internal/dedupe/minhash.go`
  ([NOTICE](../NOTICE)).
- An index directory (`--index-dir`, `XMUSTARD_INDEX_DIR`) that another local user can
  write is refused instead of warned about, and the error names `chmod 700 <dir>`. Any
  such user could replace `index.db` even though the files in it are owner-only. Read
  and execute bits are still left as the operator chose them; only the group- and
  other-write bits (WS-FIX-11).

### Fixed
- The HTTP diagnostics run route confined nothing: `POST .../diagnostics/run` accepted
  any absolute host path for `input_path` with only an `os.Stat`, so it could read any
  file the API could. The input path is now confined to the workspace root (an absolute
  path, `..`, or a symlink that leaves the root is refused with `path escapes
  workspace`); the authority is a Go-side option the CLI sets to local operator, never
  a request field, so the route can never be promoted. Under workspace authority the
  confined input is then staged through the symlink-refusing fd walk and the normalizer
  reads that private copy, so a swap between the check and the read cannot redirect it;
  a symlink input is refused. The operator's `xmustard-ops diagnostics run
  --input-path` still reads a host path directly.
- `impact` no longer fails the whole read when the second core call that fills
  `unmapped_files` errors: the changed files and symbols still answer and the two
  unmapped fields are withheld with a warning naming the cause.
- Path-symbol materialization and the diagnostics baseline are written in one Postgres
  transaction each, so a failure partway cannot leave a path with its symbols deleted,
  a summary pointing past missing symbols, or a `diagnostic_runs` row whose findings
  never landed.
- Rendering a run plan or retrying a run is serialized through the per-run lock that
  every other run state change uses, so two concurrent retries cannot start two
  workers against one worktree (a retry is one new record tagged `retry_of` for
  lineage; the origin is refused only while that retry is still in flight) and a plan
  generated across a cancel is not written back over it. A run whose earlier retry
  finished, failed or was cancelled can be retried again, as before.
  Accepting a run that has not finished is refused (only a `completed` run has a
  result to accept), where it used to record a fix for a queued, running or failed run.

### Fixed
- Governance writes record the caller. `PUT .../policy` wrote no audit actor and
  `PUT .../security/findings/{id}/disposition` took the actor from the request body's
  `reviewer`, so a disposition event could name anyone. Both now record the
  authenticated principal (`actorOf`), and the disposition's `reviewer` and
  `risk_accepted_by` stay on the record as the analyst's notes, never as the event's
  actor. The policy and disposition stores also take the package's `lockStore` now, so
  two concurrent writes can no longer lose one another.
- The run policy's `required_verification_profile_ids` is documented as recorded, not
  enforced. Its comment claimed "must pass before complete" while no completion, review
  or merge path read it. It is now described accurately (recorded and reported by the
  workspace dashboard, not enforced) in the code, `docs/SECURITY.md` and
  `docs/PLANNED_FEATURES.md`. Enforcement would need a written rule no plan or docs
  section carries; the per-entry `verify` quorum is a separate, enforced rule.

### Fixed
- `ground` degrades a failed index section instead of failing the whole call. A core or
  git error on the drift or the working changes used to answer HTTP 500, so an agent
  got no runs, memory or session because one section could not be read. Those members
  are now null and listed in `unknown` with the reason, and the other sections answer;
  `blocked_by_dirty_state` is null when the change counts are. An unregistered
  workspace still fails (404), and a change is still the call's own error when the
  memory governor refuses it (503) or the caller went away.
- A failed policy commit no longer leaves the new memory policy on disk. `SetMemoryPolicy`
  renamed the new `memory_policy.json` inside the transaction callback, so a commit that
  failed (a full store, a refused invariant) still replaced the file while recording no
  `memory_policy` event. The file is staged before the transaction and renamed only
  after it commits; `xmustard-ops policy set` reports a rename that fails after the
  commit (the old policy stays in force) and re-running it writes the file.
- `ground`'s pending filter no longer overwrites its input. `pendingForPrincipal`
  filtered in place (`pending[:0]`), so the ranking slice the session section hands to
  `continuity` under another key lost entries the ranking listed.
- `project-info` reads compose files and the Vite config through the no-follow, bounded,
  same-fd workspace opener instead of `os.ReadFile`, so a file swapped for a symlink is
  skipped like a missing one and never read through. The Go entrypoint's `envDefault`
  hints use it too, and a symlinked compose file is no longer listed as a declared
  manifest.
- The Git index reader on a case-insensitive volume (WS-RT18b). A repository whose
  `core.ignorecase` is true — every macOS checkout, and every Linux one on a
  case-insensitive filesystem — is read now, with the same path comparison Git uses
  there, instead of being refused. `cmp_paths` was never that comparator: the index
  is byte-sorted whatever the setting says. The comparison lives in `path_starts_with`
  and the walk's cursor. It also scopes a listing and the changes against HEAD when
  the reader is opened from a directory whose spelling differs in case from the
  index's (the index records `App/`, the worktree has `app/`): with `core.ignorecase`
  set, its tracked and untracked listings and its changes against HEAD are filtered
  case-insensitively, equal to `git ls-files` and `git diff HEAD` asked with
  `:(icase)app/`. Plain `git ls-files` and `git diff --raw --relative HEAD`, the forms
  the `git` source runs, compare their own prefix byte-wise and answer empty from that
  directory, so the `git` source (and `auto` when it falls back to Git) differs from
  the reader for this repository shape. An index whose order does not match the
  repository's comparison is refused by name rather than read wrong. The refusal also
  reaches the operator on macOS now: it was filed under the canonical path on one side
  of a slot and the given path on the other, and a temporary directory is a symlink
  there.
- Confined memory no longer reaches the wrong agent's run prompt. `applyActiveContextToPrompt`
  now lists promoted context through the starting principal's reader view
  (`ListContextEntries(..., reader)`), the same WS-29b scope rule recall applies, so a
  run's prompt carries that principal's own private memory and workspace memory but
  never another principal's `private`, `dir`, `run` or `session` memory. The starter is
  bound from the authenticated token by the run routes (`request.Caller`), never from
  the request body; a path with no principal (open mode) carries workspace-visible
  memory only. `StartIssueRun`, `StartAgentQuery` (its CLI and provider paths) and an
  eval-scenario replay all thread the caller.

## [0.1.1] - 2026-09-28

Fixes v0.1.0's two release-affecting bugs and adds the Claude Code plugin, the index
watcher, a background service with store backup, and file-level `impact`. Cut from
`feat/parity-v2` at `1c64982`, with the v0.1.0 docs refresh merged in. Full notes,
measurements, upgrade steps and known limits:
[releases/v0.1.1.md](releases/v0.1.1.md). This is not a parity claim.

### Fixed
- Evidence capture works in release builds, and every capture is redacted (WS-FIX-03).
  v0.1.0 wired no redactor, so `POST .../evidence/capture` answered
  `503 redaction_unavailable` and Pi's built-in reduction, masking and compaction fell
  back to Pi's own. A streaming redactor (`redact.Writer`, 0.4 MiB live heap at most on
  16 MiB of pure secrets) now runs before any byte is retained.
- Drift is checked at every path depth: a memory anchored to `pkg/auth.go` or any
  other even-depth path was baselined as missing and never flagged stale (`7d380c4`).
- Argument errors reach the agent as `isError` results with a hint and the tool's
  arguments, where clients used to show "Empty response" (WS-FIX-05).
- Client adapter corrections (WS-FIX-04): `client=claude-code` gets Claude's shapes, an
  `"error": null` member no longer marks a hook body failed, image blocks are refused
  instead of dropped, and the Codex hook fields match what Codex sends.
- A SIGTERM right after start-up no longer skips the API's drain (WS-58).

### Added
- Claude Code plugin (`integrations/claude-code`) and hook service (WS-23): 15 hook
  events; PostToolUse replaces large native outputs with redacted, shape-matched
  reductions behind recovery handles; pre-tool hooks add index hits and human-approved
  memory; no hook allows, denies or rewrites a tool call, and the daemon starts no
  process for one. Static command-hook client `xmustard-hook`.
- File watcher and incremental refresh loop for the code index (WS-15), inside the
  opt-in resident worker (FSEvents on macOS, inotify on Linux). On a 5,000-file tree
  an edit reaches the index in p50 424 ms on Linux and 488 ms on macOS in the
  in-process loop test, and 497 ms on Linux through the API. On an unchanged tree,
  ground's drift check hashes no files.
- `xmustard-ops setup|uninstall|daemon` installs the API as a launchd agent or systemd
  socket and service with no credential in the unit, and `store backup|check|restore`
  backs up, checks and restores the governance store; the API checks its store at
  start-up and the relay waits up to 10 s for a restarting API (WS-58).
- `impact(path=)`, a file's blast radius (WS-FIX-05).
- `xmustard-ops mcp-config --client codex` prints Codex's `config.toml` table; one
  shaper per client on the capture route (WS-FIX-04).
- Tag-triggered release workflow (`.github/workflows/release.yml`), `make release` and
  `make release-sums`, and the Homebrew bump helper `packaging/homebrew/bump.sh`
  (WS-26).
- Review finding anchoring and a findings store behind the `review` build tag, off in
  release builds (WS-65, WS-66); a merge attestation citing a review record written by
  its approver is refused.
- The `parity-v1` evaluation corpus: eight tasks with hidden oracles, stale-memory and
  adversarial-injection fixtures (WS-63).

### Changed
- An unknown tool is a JSON-RPC `-32602`, no longer an `isError` result.
- `tools/list` grew by 119 bytes for `impact`'s `path` argument (8,888 B for all nine
  tools, lean profile, protocol 2025-06-18).
- Capture refuses a secret path (`422 secret_path`), a failed redactor
  (`503 redaction_failed`) and an unknown client (`400 invalid_client`); the 16 MiB
  original limit applies to the redacted bytes.
- The governance store migrates to schema version 3, which v0.1.0 cannot open.
- `codex_args` for platform Codex runs is an allow-list.
- Memory guard tests bound dirty memory strictly and RSS by build profile (WS-FIX-06);
  if/else ladders became tables and small steps, with byte-identical reducer outputs
  and unchanged goldens (WS-CQ-02); WS-26 ran `gofmt` and `rustfmt` in
  formatting-only commits, and the Go sources are `gofmt`-clean.

### Known limits
- The Pi adapter e2e passes 9 of its 18 tests: nine need a multi-page `impact` result
  that a freshly baselined fixture no longer produces (a WS-24 follow-up).
- Codex, OpenCode and Cursor get MCP configuration only; no plugin ships for them.
- The parity-scale suite has not passed its 95.4 MiB line. The full list is in the
  [release notes](releases/v0.1.1.md#known-limits).

### Docs corrected after release
- README, STATUS, ARCHITECTURE, FEATURES and the v0.1.1 release notes still said five
  binaries, `xmustard-hook` not in the archive, and the Homebrew formula pinning
  v0.1.0 after d771ea0 shipped `xmustard-hook` in the release archive and in
  `make build`/`make install`, and after 853e21f moved the formula to v0.1.1.
  Corrected the facts; no behavior changed.
- The Pi adapter e2e claim ("9 of its 18 tests") was true at the v0.1.1 cut and is
  stale since `9ea53650` (2026-10-24), which replaced the fixture; the suite passes
  21 of 21. STATUS, FEATURES, `README.md`, `integrations/pi/README.md` and the parity
  plan now say so (2026-12-06). The plan's WS-24 record also now carries the owner's
  2026-12-06 ratification of the capture `target` contract.

## [0.1.0] - 2026-09-28

First tagged release: one small, local MCP server that gives coding agents repository
grounding, code search and peer-checked shared memory through nine tools. Cut from
`feat/parity-v2` at `9086dab` and tagged at `8fca2d5`. Prebuilt archives for macOS
arm64 and Linux x86_64 are on the
[GitHub release](https://github.com/just-very-queer/xMustard/releases/tag/v0.1.0).
Full notes, install steps and known limits: [releases/v0.1.0.md](releases/v0.1.0.md).
This is not a parity claim.

### Added
- **MCP and transport.** A dedicated MCP server package on protocol 2025-06-18, still
  nine tools. Streamable HTTP at `/mcp` on the API, and `xmustard-relay`, a std-only
  stdio relay (about 2 MiB RSS, against about 14 MiB for the Go shim). Lean `tools/list`
  under per-profile byte caps, with advanced arguments documented at
  `xmustard://docs/tools`. An output budget for `ground` (`sections`, `max_chars`).
  `xmustard-ops mcp-config` prints a client entry without writing the token in it.
- **Storage and runtime.** govstore, a SQLite (WAL) governance store, with legacy JSON
  memory imported. A resident Rust worker with a Go supervisor (opt-in). A budget
  governor with a heavy slot and health counters.
- **Code intelligence.** The `index.db` code index with per-language coverage and a
  declared envelope in place of the old 800-file cap (10,000 files and 100,000 symbols
  by default; the index reports what falls outside), fifteen language packs, a Go and
  TS/JS scope and import resolver with typed edges, a resident index service, and a
  BM25 code lane with hybrid RRF fusion, snippets, reasons and signed cursors.
- **Governed memory.** Lifecycle operations (supersede, retire, retract, purge, expiry,
  compare-and-swap edits, history), provenance and evidence-bound votes, recall v2
  (ranking with reasons, filters, budgets, verification-queue views), a human-approval
  surface (`xmustard-ops approve|reject|queue`, `xmustard-ops review approve|revoke|gate`)
  and an injection-safety policy.
- **Evidence and failures.** Bounded tool results with recoverable handles for the
  nine tools. Evidence reducers per tool family for captured native output, which
  release builds refuse for now (see Known limits). `why_failed` from an evidence
  handle or a pasted log, with outcomes in `ground.recent_failed_runs`; command mode is
  off by default. A governed automatic index baseline.
- **Security.** Roles and route gates, a core-only exposure default, scoped workspace
  auto-registration and a shared redaction library.
- **Integrations, evaluation and CI.** The Pi extension, which registers the nine tools
  as direct HTTP calls plus `xmustard_expand`. Its built-in tool projection, masking and
  compaction rely on capture, so in release builds projection and compaction fall back to
  Pi's own behavior and masking covers only results that already carry a handle.
  The `xmustard-eval` outcome executor. Budget gate v2, the retrieval gate and the
  `check` CI workflow.

### Removed
- Unreachable Rust code (WS-25, PAR-RT-08): the `swarm` and `bench` subcommands with `rust-core/src/swarm.rs` and `rust-core/src/benchmark.rs`; the `lsp-references`, `lsp-definition`, `lsp-implementation`, `lsp-type-definition` and `lsp-rename` subcommands with their `lsp_session` functions; the `symbolgraph build-lsp` and `symbolgraph flow` subcommands; and port-era scaffolding with no caller (`initial_*_plan`, `run_migration_verification`, `indexcache::file_hash`). Nothing in api-go, the Makefile or scripts/ called them. `upgrade_graph_with_lsp`, `LspWorkspaceSession`, `wiki.rs` and `goalruntime.rs` stay. `rust-core/go-calls.txt` lists every core call reachable from an api-go main. It also lists the four commands kept without one: `lsp-hover`, `parse-coverage-lcov` and `run-verification-command`, whose Go wrappers nothing calls, and `semantic-search`, which has no Go wrapper. `TestCoreCallManifestMatchesGoSources` holds the file to the Go sources. The core's `go_called_commands_exist` test fails when a listed command leaves the table. `TestEveryCoreSubcommandGoCallsExists` runs each call against a core that cargo has just checked, or the one `XMUSTARD_CORE_BIN` names. The release binary is 114 KB smaller (macOS arm64). Resident memory did not change (measured on pi-mono).

### Measured
- Budget gate v2 (CI suite, Linux x86_64): 70.5 MiB for the frozen v1 workload and
  68.8 MiB for 2 agents through `xmustard-relay`, against a 95.4 MiB line.
- Retrieval gate: 21 of 21 checks.

### Known limits
- Native-output capture is off in release builds, on purpose. `POST .../evidence/capture`
  answers `503 redaction_unavailable` because no streaming secret redactor is wired into
  `captureRedactor`; only the `-tags xmustard_e2e` test build installs one. The Pi
  extension's built-in projection and compaction therefore fall back to Pi's own
  behavior, its masking covers only results that already carry a handle, and a client
  hook adapter that posts native output would get the same refusal. The production
  redactor is the next fix, planned for v0.1.1.
- Codex and OpenCode connect through MCP configuration only. There is no Codex hook
  package or OpenCode plugin yet.
- A memory anchored to an even-depth path such as `pkg/auth.go` is never flagged stale
  when that file changes.
- The full list is in the [release notes](releases/v0.1.0.md#known-limits).

---

## Pre-release history (untagged)

The entries below predate the first tag. Their version labels were never Git tags.
They describe the product as it was then, including the issue-tracker platform, the
retired Python backend and a larger MCP surface, and are kept as history.

## Untagged work, April to June 2026 (formerly "Unreleased")

### Changed
- Goal logic is now owned solely by the Rust core: `api-go/internal/workspaceops/goals.go` deletes its duplicated implementation (~326 lines) and becomes a thin delivery shim that validates the workspace and delegates create/list/get/iterate/status/ledger/context to `xmustard-core goal` via `rustcore.RunGoalCommand`. One source of truth instead of two parallel implementations; lifecycle + parity tests run the real Rust binary.
- `docs/RESEARCH_FINDINGS.md` and `docs/RESEARCH_MATRIX.md` now reflect shipped guidance, eval, verification, vulnerability, and Go/Rust migration work instead of treating those lanes as still missing.
- `docs/PLANNING.md` now tracks the next strategic lanes more explicitly:
  - threat modeling and security review
  - confidence and ticket compliance
  - semantic retrieval and issue intelligence
  - agent operations, insights, and governance
  - incremental backend migration away from Python toward a Rust-based core
- `docs/FEATURES.md`, `docs/ARCHITECTURE.md`, and `README.md` now reflect that xMustard is moving toward stronger trust, retrieval, governance, and backend-platform planning instead of simply expanding UI surface area
- backend migration planning now explicitly tracks a Rust core plus a possible Go API shell instead of assuming the HTTP layer must stay in Python until the very end
- the no-Python migration target now has a durable architecture contract, explicit three-surface agent model, and a completed `external_integrations_gateway` cutover on the FastAPI request path
- FastAPI no longer registers the integration config/test/sync endpoints, leaving those existing route paths under Go ownership while Python retains only non-request-path compatibility helpers

### Added
- **OpenAI-compatible provider integration** (`api-go/internal/workspaceops/openai_providers.go`): access any OpenAI `/v1` endpoint — Ollama, vLLM, LM Studio, OpenAI — plus vision/VLM via `image_url` content parts. Provider CRUD, `/models`, probe, `/chat/completions` (text + image parts, local-file→data-URL). Security-first: API keys are never stored — a provider records the env-var *name* and the key is read from the process env at call time. `/api/providers*` endpoints + MCP tool `provider_chat`. Verified live against a running Ollama (`/v1/models`, probe ok).
- **Context governance / multi-agent verification gate** (`api-go/internal/workspaceops/context_governance.go`): the trust layer for the MCP context engine. Agents PROPOSE entries with a `readonly`/`readwrite` permission; an entry is promoted into the active shared context only once ≥N **distinct** agents verify it. A `require_multi_agent_verification` toggle (+ per-proposal override) runs context through multiple agents or not; readonly+verified entries reject edits. `/context*` endpoints + MCP `context_propose`/`context_verify`/`context_active`. New settings: `require_multi_agent_verification`, `context_verification_threshold`.
- **Task-typed model routing** (`provider_router.go`): classifies a request into a coding sub-task (locate / code_edit_patch / multi_step_debug_reason / repo_qa_explain / test_gen_validate / vision_ui_diagnose — taxonomy grounded in the downloaded research) and resolves it to a provider+model by explicit rule or capability (vision→supports_vision provider, code→coder model). `/api/route`, `/api/route/chat`, `/api/routes` + MCP `route_model`.
- **Verified context injected into agent runs**: `applyActiveContextToPrompt` prepends the multi-agent-approved shared context to the prompt on both run paths (`StartIssueRun`, `StartAgentQuery`), so every run grounds on the same trusted facts.
- MCP server grew from 27 to **32 typed tools** (`provider_chat`, `context_propose`, `context_verify`, `context_active`, `route_model`).

### Security
- **Bearer-token authentication** (`auth.go` + `authMiddleware`): per-principal tokens (role `admin`/`agent`/`readonly`) hashed (sha256) at rest, minted via `xmustard-api mint-token <id> <role>` or `XMUSTARD_AUTH_TOKENS` env, resolved with constant-time compare. The MCP server sends its agent's `XMUSTARD_API_TOKEN`, so the **multi-agent verification gate now uses the authenticated principal as the agent identity** — one token cannot satisfy the gate as N fake agents. Token admin endpoints (`/api/auth/*`) are admin-gated; `readonly` principals can only GET; server-config mutations (settings/providers/routes) require `admin`. Modes via `XMUSTARD_AUTH` (`auto`/`required`/`off`); a non-loopback bind fails closed without auth **and** TLS (`XMUSTARD_API_TLS_CERT`/`KEY`, or explicit `XMUSTARD_ALLOW_INSECURE_BIND=1`). An adversarial review of the auth code found 7 issues, all fixed: `AUTH=off` no longer bypasses the non-loopback interlock; in open mode all unauthenticated callers collapse to one `anonymous` identity (gate stays bypass-proof); a proposer's own vote no longer counts toward a multi-agent threshold; env tokens must clear a 24-char entropy floor.
- Hardened the new provider + context-governance surface after an adversarial review found real issues: (a) the per-request `require_verification` override may now only TIGHTEN the multi-agent gate, never loosen it (closes a single-agent context-poisoning bypass); (b) provider `base_url` SSRF guard blocks link-local / cloud-metadata IPs (169.254.169.254, fd00:ec2::254, 100.100.100.200) at dial time and does not follow redirects, while still allowing loopback/RFC1918 for local model servers; (c) `workspace_id`/`entry_id` are validated against path traversal; (d) the verify endpoint only treats a literal `"true"` as approval; (e) the API binds `127.0.0.1` by default (opt out via `XMUSTARD_API_HOST`). Known limitation: the API still has no auth layer, so agent identity in the verification gate is caller-asserted — multi-agent governance assumes a trusted local network.
- `docs/research/` market scout (Sonnet agent in tmux) + live-web supplement (June 2026) + `RESEARCH_INDEX.md` mapping 12 downloaded arXiv papers (SWE-bench, SWE-agent, Agentless, OpenHands, RAPTOR, HippoRAG, CodeRAG-Bench, RepoGraph, multi-agent debate, LLM-as-judge, MemGPT, RAG) to xMustard subsystems; PDFs under `docs/research/papers/` (gitignored, kept on disk). Session narrative in `docs/BUILD_LOG.md`.
- Rust goal-runtime CLI (`rust-core/src/goalruntime.rs`, `xmustard-core goal create|list|get|iterate|status|ledger|context|lint`): wire-compatible with the Go shell over the same `goals.json`/iterations/ledger files, with a closed `GoalStatus` enum, atomic temp+fsync+rename writes, `#![forbid(unsafe_code)]`, and an anti-AI-slop linter that refuses empty/refusal content and gates completion on verifiable evidence.
- `/swarm` scaffold in Rust (`rust-core/src/swarm.rs`, `xmustard-core swarm plan|status|gate|record`): role-tagged reader/builder/critic/verifier lanes plus a deterministic controller gate (`accept | block | narrow | complete`) over goal iterations.
- Benchmark harness (`xmustard-core bench`) and `docs/BENCHMARKS.md`: reproducible goal/swarm throughput + p50/p99 latency, with peak RSS ~15 MB under bulk load (under the 50 MB runtime budget).
- `TestGoalRustWireParity` (`api-go`): round-trips a goal through both the Go shell and the Rust CLI in both directions, the safety check for moving goal-logic authority to the Rust core.
- Research frontier map in `docs/FRONTIER.md`, turning the local research synthesis into current build lanes for retrieval, symbol-aware context, eval timelines, security review depth, policy records, and review packet export.
- Issue context packets now include a retrieval ledger that explains selected evidence, related paths, symbols, related artifacts, guidance, and path-specific instructions in both Python and Go context builders, with the ledger surfaced in the issue detail UI and prompt.
- Go-owned project truth now covers the Phase 4 runtime/project-discovery closeout: `xmustard-ops` exposes `project-info`, `run-targets`, `verify-targets`, `verification-outcomes`, `verification-profile-save`, and `verification-profile-run`, with raw target ownership, truth-source, coherence, overlay, freshness, and related-target fields.
- `project-info` now carries richer runtime/config/service graph truth, including package workspaces, `go.work` groups, Go `cmd/*` entrypoints, Cargo bin entrypoints, compose relationships, Vite proxy edges, and package workspace dependency edges only when backed by manifest/config/entrypoint evidence.
- Cargo bin run targets now split into distinct service identities, while package-wide Cargo verification stays shared-scope and links back to the proven bin run targets.
- ADR `docs/plans/2026-04-18-no-python-control-plane-adr.md` locking in the no-Python target architecture: Go control-plane shell, Rust runtime/retrieval/store core, sub-500MB steady-state target, and the three agent surfaces (`works with agents`, `works within agents`, `commands agents`)
- Rust-owned architecture contract in `rust-core/src/contracts.rs` plus `xmustard-core describe-architecture`
- Go-served architecture and agent-surface inventory endpoints at `/api/migration/plan`, `/api/migration/agent-surfaces`, and `/api/agent/surfaces`
- Go-owned plugin-manifest registry plus provider integration config/test/sync routes for GitHub, Slack, Linear, and Jira, including durable activity and ticket-context artifacts behind the existing integration endpoints
- issue-level vulnerability import batch persistence via `vulnerability_import_batches.json`, including source/scanner provenance, imported finding ids, payload hash, and lifecycle summary counts for `new` / `existing` / `resolved` / `regressed`
- issue-level vulnerability import batch inspection through Python service, FastAPI route `/api/workspaces/{workspace_id}/issues/{issue_id}/vulnerability-import-batches`, and matching CLI command `vulnerability-import-batches`
- vulnerability import activity now records the durable import batch id alongside SARIF and Nessus imports
- repo-native `.xmustard.yaml` support for path-specific instructions, code-guideline references, MCP/browser-context hints, and issue-context prompt attachment
- Go parity for `.xmustard.yaml` repo-config reads and issue-context prompt attachment, including matched path instructions inside Go-built issue packets
- Issue-level threat model artifacts with backend CRUD, prompt integration, export support, and issue detail editing
- Research notes now include external security/trust references such as OWASP Threat Dragon, OWASP pytm, Semgrep Code, GitHub code scanning, and Vulnhuntr patterns
- Workspace metadata under `backend/data/` now points the self-workspace at `/Users/for_home/Developer/xMustard`
- `.gitignore` coverage for local mirrors, generated run logs, and OS junk
- initial migration working note in `docs/MIGRATION_RUST_GO.md`
- initial `rust-core/` scaffolding for scanner, repo-map, verification, and contract boundaries
- initial `api-go/` scaffolding for the future HTTP/API shell
- route-group migration inventory parity test in `backend/tests/test_api_route_inventory.py`
- Rust scanner CLI plus Python parity and adapter-path tests
- Rust repo-map CLI plus Python parity and adapter-path tests
- Rust coverage parsers for LCOV, Cobertura, and Istanbul plus Python parity and adapter-path tests
- Rust verification command runner plus Python parity and adapter-path tests
- Rust verification profile runner with retries and optional coverage artifact parsing
- Go migration endpoints for scanner, repo-map, and generic coverage parsing
- Go migration endpoint for verification command execution
- Go migration endpoint for verification profile execution
- issue-level verification profile execution endpoint and tracker persistence for coverage/activity artifacts
- Go API shell support for the issue-level verification profile run workflow with snapshot/activity/coverage writes
- Go API shell support for coverage parse, latest coverage lookup, and coverage delta from persisted tracker artifacts
- Go API shell support for verification profile list/save/delete with persisted settings activity
- Go API shell support for ticket-context list/save/delete with persisted issue activity
- Go API shell support for threat-model list/save/delete with persisted issue activity
- Go API shell support for runbook list/save/delete with persisted settings activity
- Go API shell support for browser-dump list/save/delete with persisted issue activity plus issue-context/export inclusion
- Go API shell support for issue-context packet reads, issue-work packet reads with runbook selection, and issue-context replay list/capture against persisted tracker artifacts
- Go API shell support for workspace snapshot reads, activity feeds, activity overview, sources, tree browsing, guidance discovery, and repo-map reads against persisted workspace artifacts
- Go API shell support for issue queue reads, issue drift reads, signal queue reads, and workspace drift summary reads against persisted workspace snapshots
- Go API shell support for issue create/update and saved-view CRUD against persisted tracker artifacts with matching activity records
- Go API shell support for live run cancel/retry, run plan generate/read/approve/reject, run listing/detail/log reads, run review submission, run acceptance, run insights, metrics/cost reads, critique generation/read, improvement dismissal, fix listing/recording, fix-draft generation, verification listing, and review-queue reads against persisted run and tracker artifacts
- Go API shell support for runtime listing, settings reads/writes, local agent capability reads, workspace runtime probe flows, issue-run creation, and workspace query runs against the existing settings and run artifact contracts
- Go API shell support for workspace listing, cached workspace load, worktree reads, export bundle reads, and terminal open/write/resize/read/close transport against the existing workspace registry and terminal log contracts
- Go API shell support for fresh workspace scan/load and explicit `/scan` snapshot rebuilds using Rust-backed signal and repo-map generation plus Go-side tracker artifact assembly
- Python CLI parity expansion for verification profiles, ticket context, threat models, context replays, plan/metrics/coverage/critique flows, integrations, repo inspection, and terminal transport
- Durable browser-dump artifacts for MCP/manual browser debugging context, now attached to issue context packets and export bundles
- Guidance authoring workflow with starter generation for `AGENTS.md`, `.openhands/microagents/repo.md`, and `CONVENTIONS.md`, plus workspace guidance health reporting
- Issue-context replay comparison across prompt content, tree focus, guidance, verification profiles, ticket contexts, and browser dumps, now surfaced in the API, CLI, and issue detail UI
- Verification-profile checklist items, confidence scoring, and durable per-profile execution history, now surfaced in Python, Go, CLI, and the issue detail UI
- Verification-profile reports now break execution history down by runtime, model, and branch, with matching Go API ownership and issue detail UI summaries
- Dynamic issue context now includes symbol ranking and retrieval-backed related artifacts from ticket context, threat models, browser dumps, fixes, and activity
- Eval scenarios and workspace eval reports now correlate replay drift, verification success, and run metrics through the Python API and CLI
- Eval scenarios now persist saved guidance-path and ticket-context variant selections, and eval reports now expose current-vs-saved variant drift summaries across both Python and Go
- Eval workspace reports now group outcomes by saved guidance sets and ticket-context sets with unique-run rollups, deterministic Go parity, and selected-value/cost detail surfaced in the UI
- Eval scenario reports now include baseline-aware comparisons for the same issue, surfacing guidance/ticket/browser/profile deltas and weighted preference reasons without adding new eval routes
- Eval baseline comparisons now include per-profile verification history deltas across saved variants, including runs, success rate, checklist pass rate, attempt count, and confidence-count changes in both Python and Go
- Saved eval scenarios can now launch fresh queued runs through the normal issue-run flow, with scenario overlays applied to prompt context and new run IDs appended back into the scenario record
- Eval scenarios can now be batch replayed per issue, and eval reports now include each scenario's latest fresh run plus fresh execution comparisons back to the issue baseline scenario
- Eval workspace reports now rank fresh replay outcomes across all saved scenarios for an issue, using pairwise fresh-run wins/losses/ties plus deterministic cost and duration tie-breaks in both Python and Go
- Eval workspace reports now show fresh replay rank movement versus the previous fresh replay snapshot for each scenario across Python, Go, and the UI
- Eval replay batches now persist as durable artifacts, and batch-backed trend comparisons now prefer latest-batch vs previous-batch movement before falling back to per-scenario fresh history
- Replay trend views now expose explicit latest-batch and previous-batch ids, making batch history inspectable across Python, Go, and the UI
- The Go API shell now owns eval scenario CRUD and workspace eval-report reads, with route registration moved into a dedicated registrar instead of extending the main HTTP mux tree inline
- Run insights and patch critique now include acceptance-criteria review plus scope/unrelated-change warnings derived from ticket context and worktree state

## 2026-04-14 (untagged; labelled 0.2.0 at the time)

### Added
- Repository guidance discovery for:
  - `AGENTS.md`
  - `CONVENTIONS.md`
  - `.devin/wiki.json`
  - `.openhands/skills/*.md`
  - `.agents/skills/*.md`
  - `.cursor/rules/*.mdc`
- OpenHands-style repo microagent support for `.openhands/microagents/repo.md` and related markdown files
- Run insight summaries that capture guidance used, strengths, risks, and recommendations
- Workspace guidance API and run insight API
- Workspace verification profile API for saved test and coverage commands
- Ticket-context API for issue-level upstream references and acceptance criteria
- Issue-context replay API for saved prompt snapshots
- Repo-map API for workspace structural summaries
- UI sections for repository guidance and run insights
- UI sections for verification profiles in the execution drawer and issue detail
- UI section for ticket context editing and inspection in issue detail
- UI section for issue-context replay capture and inspection
- UI section for repo-map summaries and ranked related paths
- Guidance onboarding in the sidebar, topbar, and workspace empty state
- Research synthesis document: `docs/RESEARCH_FINDINGS.md`
- Repo-by-repo research matrix: `docs/RESEARCH_MATRIX.md`
- First-party repo guidance files:
  - `AGENTS.md`
  - `.openhands/microagents/repo.md`

### Changed
- Scanner behavior now avoids noisy self-referential matches from research and generated directories
- Planning, cost, triage, verification, and review features are now reflected in the UI much more completely
- Verification commands are now treated as saved workspace artifacts instead of ad hoc operator text
- Imported issue references are now normalized into durable ticket-context records instead of being lost in sync metadata
- Issue prompts now include structural repo-map context and ranked related paths
- `docs/PLANNING.md`, `docs/FEATURES.md`, `docs/ARCHITECTURE.md`, and `README.md` now reflect current implementation instead of the original sketch roadmap
- Frontend effect wiring in `App.tsx` was tightened to keep lint clean while guidance and insight state updates stay stable

## 2026-04-10 (untagged; labelled 0.1.0 at the time)

### Added
- Project renamed from Co_Titan_Bug_Tracker to **xMustard**
- Branch: `alpha.test.001.ideation.architecture.o1`
- Research folder with 11 cloned reference repositories:
  - OpenHands, SWE-agent, AutoCodeRover, Aider, cline
  - pr-agent, qodo-cover, trIAge, vulnhuntr, openhands-resolver, auto-code-rover
- New documentation:
  - `docs/ARCHITECTURE.md` - Updated architecture with new features
  - `docs/PLANNING.md` - Implementation roadmap
  - `docs/FEATURES.md` - Detailed feature specifications
- **Phase 2: Planning Checkpoint System** (backend complete, UI pending):
  - `PlanPhase`, `PlanStep`, `RunPlan` models
  - `planning` status for runs
  - Plan generation, approval, rejection logic
  - API endpoints: `/runs/{id}/plan`, `/plan/approve`, `/plan/reject`
  - Approval gate in runtimes with `wait_for_approval` support
  - Frontend types and API functions for plan handling

### Changed
- README.md - Updated with new project name, features, and research references
- package.json - Renamed to `xmustard-ui`
- pyproject.toml - Renamed to `xmustard-backend`
- WorkspaceSidebar.tsx - Updated branding to "xMustard Bug operations"
- App title changed to "xMustard"

### Planned Features (Phase 2+)
- [ ] F1: Planning checkpoint system - UI integration (Phase 2.2)
- [ ] F2: Cost tracking
- [ ] F3: Issue quality scoring
- [ ] F4: Coverage verification
- [ ] F5: Post-run review artifacts
- [ ] F6: Multi-agent orchestration
- [ ] F7: GitHub integration
- [ ] F8: Slack integration

---

## Previous (Co_Titan_Bug_Tracker)

See git history for previous changelog entries.
