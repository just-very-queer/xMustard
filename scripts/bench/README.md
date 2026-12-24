# Benchmarks and gates

All scripts start the real API, MCP shim and Rust core built from this checkout against
scratch repositories and data roots. None of them talks to a model provider.

| Gate | Command | What passes |
|---|---|---|
| Retrieval | `make bench-retrieval` (`retrieval-gate.sh`) | 12/12 gold queries and 10/10 spans in the top 5, gold-path MRR@5 1.0, 6/6 body-term queries, cold, warm and after a one-file edit (thresholds in `gold/queries.json`, WS-18); WS-N30 also gates the engine lane's AUC-Coverage per pass against the measured baseline (`lane_min_auc` in `gold/queries.json`; a path shared by several queries is one item per query). It does not gate Redundancy: each query runs once per pass, so a (query, gold item) pair is delivered at most once and each pass records `redundancy: 0.0` with a note for a future pass shape — both lanes' measured Redundancy headlines are the eval report's `gold_headlines` |
| Budget v1 (frozen at `6411f391`) | `rss.sh` | sampled tree peak ≤ 100,000,000 bytes on the 501-file workload |
| Budget v2 | `make bench-gate` (CI suite), `make bench-parity` (parity-scale suite) | summed PSS of the xMustard-owned tree ≤ 95.4 MiB on a valid, complete workload (summed ps-RSS where the platform has no PSS) |
| Gate v2 unit tests | `make bench-test` | stdlib `unittest`, no binaries needed |
| Edit-location gold (WS-N18, C-FRAMES.1) | `make bench-editloc` (`editloc_gold.py`) | not a gate: coverage@1 and precision@k of `symbolgraph edit-location` over the checked-in 10-case own gold (`editloc-gold/cases.json`), with the `exact\|lower_bound` marker pinned per case; plus the task-stage cases (pasted tracebacks, panics and compiler locations, C-FRAMES.1) measured through `search mode=task` on the real API, each with its own floor (`task_coverage_min`, and `traceback_coverage_min` on the traceback cases alone, counting only ranges the `frame` lane produced), and the edit-location cases' own wording sent through `search mode=task` (`"input": "issue"`, C-FRAMES.2) with its own floor (`issue_coverage_min`); an issue case with `"via_lane"` counts only the ranges that lane produced. The task stage builds and starts `xmustard-api`, so the suite needs Go as well as the release core. A regression floor for both stages, not ContextBench's verified subset (whose measurement is open under OQ-N18), never a competitor claim |
| Co-change (EVAL-COCHANGE) | `make bench-impact` (`cochange.py`; local or nightly, networked) | a per-language ratchet, never an absolute threshold: impact's precision@10, recall@10, recall@20 and F1@10 (seed's referrers plus the walk from the seed's changed symbols, graded by the commit's other changed files) and the companions' recall@5 and precision@5 (the reference `holdout` and the core's own `core`) hold their floors in `cochange_baseline.json` within its tolerance; the circular upper bound is reported, never gated |
| Retrieval NL (EVAL-NL) | `make bench-retrieval-nl` (`retrieval_nl.py`) | not a gate yet (report-only until three stable runs set its floors): file recall@5/@10, symbol hit@10, MRR@10, nDCG@10 and context cost (characters up to the first gold hit, rendered by `xmustard-eval budget-render` at the search tool's default `max_chars`) on 300 commit-derived cases (`gold-nl/cases.json`, `ident`/`nl`/`long` subsets) and 50 hand-written ones (`gold-nl/hand.json`: 40 concept, 10 two-hop, over `gold/repo` plus `gold-nl/distractors`), against the resident core worker, with per-lane ablation through the hidden `XMUSTARD_SEARCH_LANES=-<lane>` switch; it fails on a harness error, an index that does not answer the text lanes, a page that does not render through the budget ladder, or when `gold-nl/derive.py` does not regenerate `cases.json` byte for byte. `XMUSTARD_NL_REPO` names a clone holding the pinned commit when the checkout is shallow; without one the commit set and its regeneration check are reported as skipped and the run as incomplete (`--require-commit-set` fails instead). The default lanes run alone, so only their latency is a single worker's. `--task` (C-FRAMES.2) also builds and starts `xmustard-api` and measures `search mode=task` on the same cases (each range read as a hit over its lines), reported apart as `task`, with each case's latency split by whether the page has neighbour seeds; `--task-worker` runs that API with the resident worker |
| Streaming-runtime baseline (WS-RT1, box only) | `rt_fixtures.sh <dir> nested t100k t1m u200k`, then `rt_baseline.sh <dir> <out> <case>...` | not a gate: records wall time, peak RSS and the core's `pass_counters` per call, and the API's `core_passes` growth per API call |

## Budget gate v2 (`rss_bench_v2.py`)

The gate is summed PSS of the xMustard-owned tree, limit 1e8 bytes (95.4 MiB). Every
100 ms one `ps` snapshot, v1's call, finds and attributes the processes, and
`/proc/<pid>/smaps_rollup` gives each owned process's PSS.

Until 2026-10-23 the gate was summed ps-RSS, v1's metric. That day the owner moved it to
PSS (decision G5.10) and kept the line. ps-RSS counts a page that N processes share N
times: on a `ubuntu-latest` runner (Ubuntu 26, THP always), one v1-workload run read
105.1 MiB summed ps-RSS and 79.1 MiB summed PSS. Summed ps-RSS is still reported beside
the gate, labelled.

- An owned process that exited between `ps` and its probe counts its ps-RSS, an upper
  bound on its PSS. The report counts these.
- A live owned process whose PSS cannot be read makes the run **INVALID**.
- macOS has no PSS, so the gate there stays summed ps-RSS, which is never below PSS. The
  report's `gate_metric` and every label say which metric gated.
- The run executes the core and the relay from copies in its own work directory. PSS
  splits a file page among every process that maps it, so a core that another process
  runs from the same file would make the tree read low.
- PSS still counts private anonymous memory in full, so transparent huge pages still
  inflate it.

A run that lost a root, had a `ps` error, skipped a step or failed a workload check is
**INVALID**, never PASS. So is a run whose sampler raised, whose sampler thread ended
before the workload, or whose last sample is more than 5 s older than the end of the
workload.

Reported beside the gate, per process and per component:

- summed ps-RSS of the owned tree, with its peak step, and RSS per component;
- footprint: `phys_footprint` on macOS, PSS and USS on Linux;
- anon versus file-backed resident memory at the tree peak (Linux `RssAnon/RssFile/RssShmem`,
  macOS `TASK_VM_INFO` internal/external); both sum to the RSS `ps` reports;
- the unsampled per-process peak (macOS lifetime max footprint, Linux `VmHWM`), storage
  bytes read and written, and the number of processes seen (a lower bound);
- per-tool MCP accounting: calls, argument and response bytes, a bytes/4 token estimate,
  latency, and the files and bytes the result says it parsed; plus the API's own
  `/api/health` data-movement counters when the API exposes them.

Attribution comes from `budget_ledger.json` `process_roles`. Registered roots carry their
role; descendants are classified by executable. External processes (LSP servers,
compilers, tests, shells, agent CLIs) and their descendants are reported on their own
lines and never counted, except xMustard binaries: a hook client, shim, relay or core
found below an agent or any external process counts toward the gate again, with its own
descendants. Unknown children of owned processes count as owned. A child still running its
parent's image (forked, not yet exec'd) counts as `fork_pre_exec`: summed ps-RSS counts its
copy-on-write pages a second time, while PSS, and so the gate, counts them once.

Scenarios (`--scenarios a,b` or `--suite ci|parity`):

- `v1-workload` (CI) runs the frozen v1 workload through v1's own code, with v1's sampler
  and the v2 sampler side by side. A disagreement beyond `tolerance.v1_crosscheck_mib`
  invalidates the run, and so does any external line (the frozen workload launches none,
  and v1's number cannot see an owned process misfiled as external).
- `agents-2-small` (CI for the workstreams that designate it): 2 agents on the same
  generated 501-file fixture (`v1-generated`, pinned by hash, no network), over HTTP MCP
  when the API serves `/mcp` and through one stdio Go shim each otherwise. WS-13's saving
  is measured here. It is not in the suite every pull request runs: at this HEAD its two
  shims and concurrent per-call cores reach the gate (69.9-96.8 MiB over three runs of one
  build on a loaded M1).
- `agents-2-relay` (CI): 2 stdio agents through the native `xmustard-relay`, launched
  exactly like the Go shim; skipped until the revision has a relay and `/mcp`.
- `agent-loop` (by name, not in the CI suite yet): `xmustard-agent`, xMustard's
  own agent loop, runs the harness demo's three-turn session (`scripts/demo/session-script.json`)
  on the demo's fixture (`demo-shop`, copied from this checkout and pinned by hash). The agent
  is a first-party binary, so it counts in the tree as `xmustard-agent`; the scripted model
  endpoint and what the agent's `bash` tool runs are external lines. A run in which the agent
  was not sampled, or a step of the session is missing, is INVALID. Skipped on a revision
  without the agent. It stays out of the CI suite while the Go daemon's footprint p50 under this
  workload (about 31 MiB) is over its ledger allowance; it joins once that holds.
- Parity scale, over the pinned composite fixture (cline + pi-mono + OpenHands without
  `enterprise/`, 7,288 files): `agents-1/2/4`, `reindex-during-queries`,
  `snapshot-swap-under-load`, `captures-during-index`, `two-hot-repos`,
  `four-agents-four-worktrees`, `watcher-on`. A scenario whose product feature is absent
  is reported as skipped with the missing requirement: `watcher-on` needs the watcher,
  `snapshot-swap-under-load` needs the resident index's `snapshot_generation` marker and
  checks that it advanced while the agents were querying.
- `--core-worker` runs every API of the run (the feature probe too) with the resident
  core worker (`XMUSTARD_CORE_WORKER=1`). The resident index service and the watcher
  (WS-15) live in that worker, so `watcher-on` runs only with it, and the
  `rust_index_service` line has a process to measure only with it. The report records
  `core_worker`, and `--workstream` refuses a `--baseline` measured the other way. It
  likewise refuses a `--baseline` gated on another metric. A report without
  `gate_metric` is from before G5.10, so it gated ps-RSS. `ledger --head --baseline`
  refuses the same mix.

Feature markers are on only by `feature_on_rule` in `parity_fixtures.json`: a scalar that
is not null, false, 0 or an off word, or an object with an `enabled`, `state` or `status`
field that is on. An object without one of those fields, or a list, is off, and an off
observation is kept over later on ones. The parity-scale claim is established only when
every parity scenario ran and passed with agents over HTTP MCP, the watcher, static
embeddings, no file cap, the resident index, and all 17 grammars. The report lists exactly
what is missing. `--require-parity-claim` makes that fatal.

Outputs: `<out>/report.json` and `<out>/report.md` (`--out`, default `bench-out/gate-v2`).
A single run of a borderline scenario can land on either side of the gate (agents-2 measured
79.4-97.0 MiB across three runs of one build), so decisions use `--repeat 3`. The reported
run is the median-peak run among the valid repeats (an invalid repeat is never the
measurement), and any non-PASS repeat fails the scenario with the most severe verdict
(FAIL over INVALID). The ledger compares per-metric medians over the valid repeats, and
only when most repeats are valid: one invalid repeat of three drops out, two leave the
scenario unmeasured.

### Fixtures (`parity_fixtures.json`)

Apache-2.0 and MIT sources only (GitNexus is PolyForm Noncommercial and is not used),
plus `generated.v1-generated`, the frozen v1 generator's output, built locally.
Each is fetched at its pinned commit into a scratch cache (`--fixture-cache`,
`XMUSTARD_FIXTURE_CACHE`, default `$TMPDIR/xmustard-parity-fixtures`), local
`research/` mirrors first, then upstream. It is checked against the pinned commit and
tree id, rebuilt from git objects (no eol or LFS filter touches the bytes), and verified
against the pinned workspace tree id, file count and on-disk content SHA-256. Every
scenario verifies its private copy again. `rss_v2.sh fixtures` fetches and verifies
without measuring; `rss_v2.sh fixtures --compute-pins` prints the values to pin after a
deliberate commit bump.

### Budget ledger (`budget_ledger.json`)

- `components`: the §7.2 design lines, each placed on a process role.
- `go_daemon_suballocation`: the §7.3 items inside the daemon line; each go_daemon
  workstream names its `item`.
- `workstreams`: each workstream's MiB line, its process and, where the line only shows
  at a larger scale or over another transport, the `scenarios` it is measured on.
- `tolerance`: noise allowances (tree peak, per-process p50 with overrides, v1 cross-check).
- `reconciliation`: the owner decision the ledger still needs (status `open`).

`rss_v2.sh ledger` reconciles the design lines, the §7.3 items and the workstream lines
against the measured p50 and exits nonzero while any process is projected over its design
line. Its bare form exits 1 on today's ledger (the `reconciliation` block records why,
and the owner's decision clears it); it is the `make bench-reconcile` target, which
`.github/workflows/check.yml`'s `bench-unit` job runs on every pull request, so the
number is reported and no pull request has to discover it locally. It does not fail the
job yet: the decision is open, so a red there would block every pull request on a budget
the owner has not set. The lines of workstreams already merged into the measured revision
(`reference_measurement.included`) are inside the measurement and are not projected
again. With `--workstream WS-NN` (on `run` with `--baseline`, or on `ledger` with
`--head` and `--baseline`), each common scenario is checked:

- tree: owned summed ps-RSS peak delta ≤ line + 10 MiB. This check stays on ps-RSS, the
  basis its lines and tolerance were set on; a report from before G5.10 has only its gate
  peak, which was ps-RSS. The owned+external peak delta must meet the
  same allowance, and a negative delta counts only net of external growth (moving work
  into an external process is never a saving). A peak delta is the smaller of the median
  delta and the max delta over the valid repeats: these peaks are bimodal (on Linux the
  Go daemon's RSS at the peak sample was 21.9 MiB in a low `v1-workload` run and 28.9 in
  high ones), and the medians of three runs of one revision ranged 69.1-81.0 MiB while
  the maxes stayed within 5.7 MiB;
- process: the workstream's process p50 delta ≤ line + its tolerance (footprint p50 when
  both runs have it, because RSS p50 of a Go process on macOS moves with lazily reclaimed
  and compressed pages; the RSS delta is reported beside it);
- every other owned component: p50 delta ≤ 0 + its tolerance;
- design: head p50 (footprint when present, else RSS) against a bound per process. On a
  CI-suite scenario, a process within its §7.2 design line at the ledger's reference must
  stay within design steady + tolerance whatever the base shows, so small in-tolerance
  deltas still fail once they add up. A process already over its line at the reference
  (today's stdio shims and per-call cores) is bounded on the reference scenario by the
  sum of its reference p50 (on the head's basis: footprint p50 when the reference has
  it, else RSS), the lines of the workstreams merged since, its own positive line and
  the tolerance. The merged workstreams come from the first-parent merge commits in
  `reference_measurement.base_commit..<base revision>` (`merge: parity/ws-NN into ...` or
  GitHub's `Merge pull request #N from .../ws-NN`); `merged_since` lists only those merged
  without a merge commit (squash or rebase). On other scenarios, and for that cumulative
  bound, the check is base-aware: it fails the pull request that crosses the bound, and
  reports an overrun the base already had without blocking (the delta checks still bound
  its growth).

A line applies as declared on its designated scenarios and only as a ceiling
(max(line, 0)) elsewhere. Verdicts: **FAIL** (blocks CI; also when a designated scenario
ran on both sides without a valid run on one, or was measured at the base and skipped at
the head, so an unmeasured line never merges silently), **NOT_CHECKABLE** (the designated
scenarios were not run, or cannot run at the base), **BELOW_RESOLUTION** (every check held,
but |line| is smaller than its check's tolerance, so the line itself, or a saving such as
WS-25's 2 MiB, is not verified; only a larger overrun would have been seen), **PASS**. A
resolvable saving is enforced to within the tolerance: WS-49's -4 MiB must show at least
1 MiB.

CI measures the pull request's base revision and the head on the same runner (three
repeats each) over the CI suite plus the workstream's designated scenarios
(`rss_v2.sh ci-plan --branch REF`, which takes the workstream from a branch path segment
starting `ws-NN`). What blocks the pull request (`gate_blocking` in the report):

- a CI-suite scenario's own gate verdict: any repeat whose summed PSS is over 95.4 MiB, or
  an invalid run;
- a designated scenario outside the CI suite only on a regression beyond noise: the base's
  median gate peak (the gated metric, summed PSS since G5.10) was within the gate, the
  head's is over it, and the owned ps-RSS peak delta (the smaller of the median and max
  deltas, `tree_peak_key`) is over `tolerance.tree_peak_mib` (10 MiB). The delta is taken
  on ps-RSS, not on the PSS gate median: the tolerance was calibrated on ps-RSS tree peaks
  and is not a PSS median allowance (G5.10 moved only the gate). A report from before
  G5.10 has no ps-RSS series, so its gate peak — ps-RSS then — is the delta's basis.
  Identical code blocked 140 of the 729 combinations of three repeats drawn from agents-2's
  recorded darwin peaks (79.4, 87.2, 97.0 MiB) under the medians-only rule, 49 with a 10
  MiB margin on the medians, and 7 now. On Linux agents-2 sits at the gate and its peak
  is bimodal (twelve runs of `c3603a2`: three at 80-81 MiB, nine at 94-97): one revision
  measured as base and head through the CI commands gave medians 80.2 and 97.1 MiB, which
  the median margin would have blocked; drawing base and head triples from those twelve
  runs, the median margin blocks 4.6% of the draws and the current rule 0.17%. An overrun
  the base already had is reported, not blocking. A side without a measurement (most
  repeats invalid) blocks: re-run. A workstream whose acceptance is the absolute gate on
  its scenario opts in with `gate_blocking: true` (WS-13, WS-30, WS-55), and its
  designated scenarios then block like CI-suite ones;
- a scenario the base could not run (skipped for an absent feature): the head's own
  verdict, since the pull request introduced it;
- a scenario the base ran and the head skipped, CI suite or not: the pull request removed
  a measurement (after WS-13, a broken `/mcp` probe would otherwise skip `agents-2-relay`,
  the only CI measurement of the HTTP transport, silently);
- a FAIL from the ledger check.

The check uses the base revision's ledger; a pull request that changes any non-prose
ledger value (`rss_v2.sh ledger --diff BASE_LEDGER`) fails unless a maintainer adds the
`budget-ledger-change` label. A base that has no ledger does not fall back to the head's
silently: a pull request that adds one is measured against its own file (there is no
other) and fails until the label approves it, since its own file is the governance
artifact it is writing. The measuring code and the workflow still come from the pull
request, so `.github/CODEOWNERS` names the owner for `scripts/bench/` and `.github/`.
There is one owner, who also authors these pull requests, and GitHub does not count an
author's own approval: until a second code owner exists, changes to the gate and the
workflow are self-reviewed, and "Require review from Code Owners" (not enabled on `main`
or `feat/parity-v2` as of 2026-09-25) could only be met by an admin bypass.

The base revision is measured before the head, and its exit status is kept
(`bench-out/base-status`) rather than discarded: a base FAIL is the inherited overrun the
head's regression rule compares against, so it does not end the job, but a base that
produced no measurement (any other nonzero exit, or a report with no scenario that ran)
fails it — a broken run is not a baseline to compare the head with.

`reference_measurement` was measured on Linux (a shared 6-core Ubuntu box, not a GitHub
runner) by the budget-gate job's own commands: the base run of a pull request from
`parity/ws-10` into `feat/parity-v2` at `c3603a2`, with RSS and PSS p50 per process. Its
`gate_peak_mib` (69.1) is a summed ps-RSS gate peak from before G5.10; `footprint_peak_mib`
(54.9) is the summed PSS peak. The tolerances were measured on a loaded M1 (darwin, where
footprint is `phys_footprint`); the Linux observations are in `tolerance.basis`. The
10 MiB tree tolerance was set on ps-RSS peaks before G5.10; the regression rule applies it
to ps-RSS peak deltas (not to PSS medians), the same basis ledger_check's tree check uses.
Replace both with data from the first CI runs before relying on the design and cumulative
bounds there.

### First CI run (owner or orchestrator)

Agents do not push, so the workflow has been checked statically (`actionlint` with
shellcheck) and its commands run on a Linux box, not on GitHub. On the first run, a test
pull request from `parity/ws-10` into `feat/parity-v2` (both pushed first):

1. Record the verdict and duration of `backend`, `bench-unit`, `integrations-pi`,
   `core-release`, `retrieval-gate` and `budget-gate` (each has a timeout; a cold Rust
   cache is the slow case). On the 6-core Linux box, running each job's commands took
   0.6 min (`core-release`, cold), 1.4 min (`backend`, warm Go cache), 2.5 min
   (`budget-gate`) and under 0.3 min for the others. `parity-scale` runs only on the
   schedule or a manual dispatch with `parity: true`.
2. `bench-unit` must report `test_linux_probe_reads_a_live_child` and
   `test_live_ps_parses_and_attributes_this_platform` as run, not skipped: they are the
   procps `ps` parse and the `/proc` smaps_rollup, status and io probes.
3. `budget-gate`: the step summary and the `budget-gate-v2-report` artifact hold
   `bench-out/base` and `bench-out/head`. Check that the base worktree step ran, both sides
   measured `v1-workload` three times with `probe: linux`, the footprint column is PSS,
   `agents-2-relay` is skipped on both sides until WS-13, `gate_blocking` names workstream
   WS-10, and the ledger check verdict is BELOW_RESOLUTION (WS-10's line is 0).
4. Compare the runner's per-process p50, repeat spread and v1 cross-check difference with
   `tolerance` and `reference_measurement`. Replace `reference_measurement` with the
   runner's base measurement (both p50 maps; `base_commit` the base revision measured,
   `included` the workstreams merged there, `merged_since` empty) and recalibrate the
   tolerances, including the 10 MiB regression margin, from the repeat spread. That pull
   request needs the `budget-ledger-change` label.
5. Enable branch protection on `main` and `feat/parity-v2` with this workflow's jobs as
   required checks, and add a second code owner or keep the self-review note above.
6. `rss_v2.sh ledger` exits 1 until the owner records the reconciliation decision in
   `budget_ledger.json` (`reconciliation`). CI runs it now (`make bench-reconcile` in
   `bench-unit`) and reports it; the step is `continue-on-error`, so the red blocks
   nothing until the decision lands — then drop `continue-on-error` and the bare ledger
   becomes the gate the ledger describes.

## Co-change harness (`cochange.py`, EVAL-COCHANGE)

Grades impact ranking and co-change companions by what authors changed together, never by
the graph that makes the prediction. Targets (`cochange_baseline.json` `targets`):
xMustard itself at a pinned commit, from this checkout's history (the remote when the
checkout lacks the commit), and the `cline`, `pi-mono` and `openhands` fixtures, fetched
at their pinned commits with their `history_depth` from `parity_fixtures.json` into
`--cache` (default `$XMUSTARD_FIXTURE_CACHE/xmustard-cochange`, else the temp dir). A
cached checkout is reused only at the pinned HEAD and depth with a clean working tree
(`git status` shows nothing but the harness's own untracked `.xmustardignore`); otherwise
it is fetched again, since the index reads the working tree. `openhands`' `enterprise/`
stays out of the index (an untracked root `.xmustardignore`, rewritten from the fixture's
`exclude` list on every run and removed when the list is empty) and out of both truths.

- Selection: the last N=300 non-merge commits before the snapshot that change 2-20
  source files, all present at the snapshot. A present path is a source file when the
  snapshot's index has it; a path only in history is classified by extension. Every
  passed-over commit is counted by reason (`snapshot`, `no_parent`, `no_source_files`,
  `single_file`, `too_many_files`, `not_at_snapshot`), `reached_n` says whether the
  history had N, and `fingerprint` is a SHA-256 over the selected commits and their
  source files. `cline` reaches 185 of 300 (it moved its tree, so older commits name
  files absent at the pin): its floors are over 185 graded commits, not 300.
- `impact`: the seed is the first changed source file in sorted order; the truth is the
  commit's other changed source files. The prediction is `symbolgraph impact-file`
  (`impact path=`, depth 2) united with the depth-2 walk from only the seed file's
  changed symbols. The plan names those symbols through `impact scope=commit
  head=<sha>`; the MCP tool serves that scope with the core's `symbolgraph changes`
  (`workspaceops.DetectChangesCtx`), so the harness calls `symbolgraph changes
  --scope=commit --head=<sha>` directly and maps the seed file's symbols onto the
  snapshot's index. The walks run with `include_tests=true`: the truth counts a
  co-changed test file like any other source file, so a predictor that never listed
  tests could not reach it. `first_visit` ranks by hop count, then path; `weighted` is
  reported unavailable until the core has `order=score` (C-WEIGHTED). A failed or
  unlaunchable core call, or a walk that hit its time budget, is an error row, kept in
  the report and out of every aggregate. Quietly thinner predictions are counted per
  variant, not hidden: `seed_walks_unmatched` (a seed symbol's UID that the index's
  lookup did not match, so its walk named no target), `rows_with_unmatched_walks`,
  `seed_symbols_truncated` (more than 50 changed symbols), and `changes_partial` and
  `changes_truncated` (rows whose `changes` call was cut short). The circular upper
  bound grades the same ranking against the truth plus the seed's depth-1 referrers:
  reported, never gated.
- `companions`: the same commits; the seed is held out and predicted from the rest, top
  5, in two variants. `holdout` is the harness's reference predictor: association rules
  over co-change counts from strictly earlier commits (confidence, then support, then
  path), unfloored. `core` is the product's answer (C-COMPANIONS): `xmustard-core
  changetrack companions --head=<sha>^ --allow-shallow -- <root> <rest>`, history read
  at the commit's parent with the core's own window, commit-size cut, recency weight
  and support and confidence floors, graded on its top 5 as served (a non-source
  companion takes a slot like any other). `--allow-shallow` exists for this harness
  only: the fixtures are fetched at a pinned depth, far past the commits graded. An
  answer other than `ok` is an error row; a core without the subcommand reports `core`
  unavailable.
- Gate: each target's floors were measured at a snapshot, N, protocol and selection
  fingerprint; another one is incomparable and fails until `--reset-baseline`. Each
  gated mode and variant must grade at least its floor's `rows` for `all`, less
  `row_tolerance` (0): error rows stay out of the means, so this check is what fails a
  run where predictions turned into errors. A metric fails when it drops more than
  `tolerance` below its floor; a language with fewer than `min_rows` rows is reported,
  not gated, and `all` always is. A variant with floors that the run asked for but
  could not measure (`weighted` reported unavailable) fails; one the run did not ask
  for (`--variants`, `--modes`) is skipped. `--update-baseline` raises floors (never
  lowers them) and leaves alone a mode and variant that graded fewer rows than its
  floors. `--reset-baseline` replaces a target's floors only from a run that measured
  every mode and variant the target has floors for, with no error rows; otherwise it
  leaves them alone and exits 1 (a narrower `--modes` or `--variants` is refused before
  anything runs). `--no-gate` reports only.

The workflow `.github/workflows/cochange.yml` runs it nightly and on demand.
