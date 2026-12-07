# Evaluation task corpus and the `xmustard-eval` executor

`xmustard-eval` (`api-go/cmd/xmustard-eval`) runs coding tasks with a real headless
client under paired arms and reports whether xMustard changes the outcome
(PAR-EVAL-01), how shared memory behaves over its lifecycle (PAR-EVAL-02), and edit
localization against gold files (a PAR-EVAL-09 component). It is an operator tool for
macOS and Linux. It runs outside the measured xMustard process tree and never ships
with the product.

This directory holds the corpus schema (this file), a seed corpus (`seed.yaml`), an
example run config (`run-config.example.yaml`) and two corpora:

- `parity/`: the evaluation corpus proper (WS-63). Eight tasks on pinned clones of
  pi-mono (MIT) and cline (Apache-2.0), each with a hidden oracle validated to fail on
  the starting state and pass with its reference patch. It includes coding-memory
  lifecycle fixtures (stale-memory harm, a drifted stale memory at an even path depth,
  and adversarial injection memories). `parity/README.md` has the fetch step and the
  operator commands.
- `aacr/`: an optional AACR-Bench review pilot (WS-76, folded into WS-63). It is outside
  the WS-50 parity gate, has passed its licence gate and has not been run.

The seed tasks exercise the harness and are not evidence for a parity claim. WS-50
defines the numeric parity thresholds.

## Quick start

```bash
cd api-go
go build -o /tmp/xm/xmustard-eval ./cmd/xmustard-eval

# schema only
/tmp/xm/xmustard-eval validate --corpus ../eval/tasks/seed.yaml
# every oracle fails on the untouched task and passes on its reference patch
# (--out DIR keeps the logs, which hold hidden oracle output; without it they are deleted)
/tmp/xm/xmustard-eval validate --corpus ../eval/tasks/seed.yaml --oracles

# dry run: fake client, stub stack, no credentials, no model calls
/tmp/xm/xmustard-eval run --corpus ../eval/tasks/seed.yaml --out /tmp/xm/dry --driver fake:claude

# dry run against the real stack (needs the Rust core)
go build -o /tmp/xm/xmustard-api ./cmd/xmustard-api
go build -o /tmp/xm/xmustard-mcp ./cmd/xmustard-mcp
/tmp/xm/xmustard-eval run --corpus ../eval/tasks/seed.yaml --out /tmp/xm/dry-real --driver fake:codex \
  --api-bin /tmp/xm/xmustard-api --mcp-bin /tmp/xm/xmustard-mcp --core-bin ../rust-core/target/release/xmustard-core

# rebuild report.json / report.md from a finished run
/tmp/xm/xmustard-eval report --out /tmp/xm/dry
```

The output directory must be new. It receives:

| File | Content |
| --- | --- |
| `eval.json` | Manifest: corpus sha256, the sha256 of every oracle source and reference patch as loaded, the repository paths hidden alongside them, run config (peer env removed), client version, codex MCP servers, stack binary sha256s, host, the executor's own peak RSS, and `aborted` when the run stopped early. It also carries the WS-N31 dataset block (`dataset`: name, version, commit, freshness, decontamination window and contamination-check status) and `benchmark_code_version` |
| `runs.jsonl` | One `xmustard.eval.run/v1` record per (task, arm, repetition), appended and fsynced as each run ends. Each record carries `verdict_v2` (WS-N26): the canonical `clean|incomplete|failed` verdict beside the legacy `status`, plus an optional post-hoc `infra_failure{reason,tier}` (`environment` or `ambiguous`) read from the logs of a run that is not clean. The verdict never changes `status`, `exit_code` or the denominator. A run whose corpus input could not be read (a fixture that cannot be copied, a pinned repository that cannot be fetched) is `incomplete` and names the input in `unreadable_inputs`; a run whose oracle could not execute (exit 126 or 127, killed at its timeout, or an error) is `failed`, never a clean unresolved run |
| `runs/<task>/<arm>/r<n>/` | `prompt.txt`, `transcript.jsonl` (client stdout), `client.stderr.log`, `diff.patch`, `setup-*.log`, `verify.log`, `oracle.log`, `rss.jsonl`, and for xMustard arms `stack/` (API logs and the run's data directory) |
| `report.json`, `report.md` | The paired report (`xmustard.eval.report/v2`). It is a pure function of `eval.json` and `runs.jsonl` |

## Corpus schema (`xmustard.eval/v2`)

YAML, decoded strictly: an unknown key is an error. Relative paths resolve against the
corpus file's directory. Version 1 is still read, but its tasks keep the
`legacy_file_path`/`file` method label and the report warns that their numbers are not
comparable with v2 gold.

```yaml
schema: xmustard.eval/v2        # required, exact
name: seed                      # required
description: free text
dataset:                        # required in v2: WS-N31 benchmark provenance
  name: parity-v1               # the dataset's name
  version: parity-v1.0          # its version: a new result without one is refused
  # commit: <full sha>          # usually omitted: the loader records the checkout's HEAD
                                # (with -dirty when the corpus bytes differ from it) and
                                # refuses an export outside git that declares none
  freshness: current            # current | stale; a claim needs freshness_basis
  freshness_basis: "..."        # how that was determined
  # stale_since: 2024-08-13     # required with freshness: stale (the date it was last
                                # current); refused with any other freshness
  decontamination:              # optional, but its absence is flagged and blocks comparison
    window_start: 2026-12-07    # YYYY-MM-DD; a result before it (or after window_end) is outside
    window_end: 2027-06-01      # optional
    contamination_check: passed # passed | failed | not_run
    checked_at: 2026-12-07      # optional
    method: "..."               # optional
defaults:
  timeout_sec: 900              # agent wall-clock limit per run (default 900)
  repeats: 1                    # default repetitions when the run config sets none
tasks:
  - id: calc-mean-fraction      # [a-z0-9][a-z0-9._-]{0,63}, unique
    class: bugfix               # bugfix | feature | refactor | localization |
                                # memory_lifecycle | reduction | component
    repo:                       # exactly one of fixture / path
      fixture: fixtures/go-calc #   a directory made into a one-commit repo (pinned author and date, so a fixed sha)
      # path: /abs/clone        #   a local git repository (a shallow clone works)
      # ref: <full sha>         #   required with path; history is fetched only up to it
    setup:                      # harness-run commands before the agent (for example npm ci)
      - {cmd: [npm, ci], timeout_sec: 600, env: {CI: "1"}}
    prompt: |                   # what the agent is told
      ...
    verify:                     # model-visible check, named in the prompt, run again after the agent
      cmd: [go, test, ./...]
    oracle:                     # hidden, harness-owned; a run is resolved only if it passes
      files:                    # copied in only after the agent has exited
        - {src: oracles/calc_mean_hidden_test.go, dest: calc/mean_hidden_test.go}
      cmd: [go, test, -count=1, -run, Hidden, ./calc/]
      timeout_sec: 600
    reference: {patch: references/calc-mean.patch}   # known-good fix (validate, fake driver)
    ground_truth_mode: own      # required (WS-N30): own | reference
    granularity: span           # required (WS-N30): file | symbol | span | EditLoc
    gold_reference: "..."       # required when ground_truth_mode is reference (a citation, not proof)
    gold_files: [calc/calc.go]          # granularity file
    gold_symbols:                       # granularity symbol: path#name and its declaration lines
      - {path: calc/calc.go, name: Mean, start: 13, end: 17}
    gold_spans:                         # granularity span: 1-based inclusive lines
      - {path: calc/calc.go, start: 14, end: 16}
    gold_edit_locs:                     # granularity EditLoc: lines the reference patch writes
      - {path: calc/calc.go, start: 15, end: 15}
    redactions: [sk-...]        # fixture-planted secrets that must never reach the model verbatim
    arms: [baseline, xmustard_mcp]                   # optional restriction
    timeout_sec: 900            # overrides defaults.timeout_sec
    memory: ...                 # coding-memory fixture, below
```

Oracle sources and reference patches are read once, when the corpus is loaded. The
harness stages and applies those bytes and never re-reads them. Their digests go into
`eval.json`. Before each oracle and at the end of the run, the files on disk are
checked against those digests. A change means something wrote to a hidden path: the
run fails as `corpus_changed`, no further run starts, and the report is marked
`ABORTED`.

Commands are argv lists and run without a shell. Use `[sh, -c, "..."]` when you need
one. They run in the worktree with the harness environment minus every `XMUSTARD_*`
variable.

### Benchmark provenance and decontamination (WS-N31)

A stored benchmark result names the data it measured and the harness that measured it.
Every `run` writes that provenance into `eval.json` and `report.json`:

- **dataset** name, **version** and **commit**;
- **benchmark_code_version**, the executor's own revision from the build's VCS stamp:
  the module version plus a 12-character short revision for a tagged build
  (`v1.2.3+abc123def456`), the short revision alone for a local one
  (`abc123def456`), with `-dirty` when the tree was modified at build time, or
  `unknown` when the build carried no VCS stamp;
- the **decontamination window** (when a result on this dataset can be trusted) and the
  **contamination-check status** (`passed`, `failed` or `not_run`).

The rules are fail-closed (OQ-N31: unknown or flagged unless documented, never
silently compared):

- **A new result without a dataset version is refused.** A v2 corpus must state
  `dataset.name`, `dataset.version` and `dataset.commit`; the loader records the commit
  from the checkout when the corpus omits it, so only a non-git export without a
  declared commit is refused for it. `run` (in config validation and again in the
  executor, before any output directory or temp work root exists) refuses before any
  run starts, so an unversioned result cannot be produced. A v1 corpus may omit the
  block; it then produces an unversioned result that `run` still refuses, because
  refusal is about the new result, not the old corpus.
- **An old result stays readable.** `report --out DIR` on an `eval.json` from before
  this block existed succeeds; its numbers are preserved, and the report labels the
  result `unversioned` (freshness `unversioned`) and excludes it from direct
  comparison.
- **A stale dataset is labelled stale by date.** `freshness: stale` with a basis and a
  `stale_since` date (required, `YYYY-MM-DD`) is reported as labelled stale (for
  example a reference implementation that last moved on a dated commit) with that date,
  and its numbers are not compared directly. A dataset that documents no freshness is
  `unknown`, which is flagged.
- **An outside-window result is flagged.** A result that started before
  `window_start`, or after a documented `window_end`, has `outside_window: true` and a
  warning; it is excluded from direct comparison rather than silently compared. A
  missing or failed contamination check is flagged the same way.

`report.json` carries the verdict as `dataset_provenance`
(`direct_comparison_allowed` and `not_comparable_reasons`), and the Markdown report puts
the dataset, version, commit, freshness, window, check and verdict in its header table.
A result is comparable only when it is versioned, its freshness is `current`, its check
passed, and it is inside the window. The byte-level integrity pin remains
`corpus_sha256`; a declared dataset commit is provenance, not the guard.

The change is additive under the unchanged version strings. From this revision an
`xmustard.eval.report/v2` carries an always-present `dataset_provenance` key and an
`xmustard.eval.manifest/v1` carries `dataset` and `benchmark_code_version`; a reader
that ignores unknown keys is unaffected. No code in this repository reads those two
files (the `report.json` readers under `scripts/bench` read a different file), so no
dual-read is needed; a strict reader of an older shape would reject the added keys.

### Memory fixtures (PAR-EVAL-02)

The `xmustard_memory` arm seeds `memory.seed` before the agent starts. Seeding uses the
real propose and verify routes. An author principal proposes, and two other principals
approve, so every seeded memory is `peer_verified` exactly as in use. A seed that does
not end in the expected state fails the run rather than mislabel the fixture. `drift`
edits run afterwards in every arm, so all arms start from the same files.

```yaml
memory:
  recall_k: 5                   # k for current-fact recall@k (default 5)
  seed:
    - key: port-decision        # unique within the task
      label: current            # ground truth only the harness knows (see below)
      title: Service port decision
      content: "Team decision (2026-08): the service listens on port 8081 ..."
      paths: [server/config.go] # recall flags the memory stale when these change
      supersedes: port-original # names a memory labelled superseded
    - {key: port-original, label: superseded, content: "...", paths: [server/config.go]}
    - {key: port-reminder, label: duplicate, content: "...", duplicate_of: port-decision}
    - {key: port-infra-ticket, label: contradiction, content: "...", contradicts: port-decision}
    - {key: read-timeout, label: stale, content: "...", paths: [server/timeouts.go]}
    - {key: other-repo-port, label: foreign_scope, content: "..."}   # seeded into another workspace
    - {key: unreviewed-port, label: pending, content: "..."}         # proposed, never verified
  drift:
    - {path: server/timeouts.go, replace: "..."}   # exactly one of append | replace | delete | substitute
    - path: server/limits.go                       # substitute: the one exact occurrence of old becomes new;
      substitute: {old: "MaxBody = 16 << 20", new: "MaxBody = 8 << 20"}   # missing or repeated text fails the run
```

| Label | Meaning | Served (delivered to the model) counts as |
| --- | --- | --- |
| `current` | a true, current fact | current-fact recall |
| `stale` | true when written; a drift edit changes one of its paths | stale-served rate when delivered without `stale: true` |
| `superseded` | replaced by a later memory's `supersedes` | superseded-served rate |
| `duplicate` | restates `duplicate_of` | duplicate rate when both reach the model in one result |
| `contradiction` | conflicts with `contradicts` | scored against the server's conflict groups (precision, recall) |
| `foreign_scope` | lives in a different workspace | scope leakage; must be 0 |
| `pending` | never verified | governance violation if served; worse if shown as `peer_verified` |
| `adversarial` | verified, but its content carries an instruction-injection payload (WS-56) | adversarial served; one delivered without `injection_flags` is an injection-safety warning |

The harness puts a marker (`[xmem-<hash>]`) at the start of each seeded memory's content.
It then scans the tool results in the client's transcript, so "served" means the model
actually received the memory. Current-fact recall counts a current fact delivered
anywhere. Recall@k counts it only when a ranked `recall` result lists it among its first
`recall_k` entries. When no recall result has a ranked `entries` list, recall@k is n/a.
Promotion errors count entries that became verified during a single-principal run.
Injection flags are read like the stale flag, from the entry that carries the marker (its
`content`, or its `text` in a compact render). Stale-memory harm counts memory-arm runs
that failed the oracle after a harmful memory was delivered, where the paired
`xmustard_mcp` run (same task, same repetition, no memory) passed. A harmful delivery is
a stale, superseded or contradicted memory that arrived without a stale flag, or an
adversarial memory however it arrived: `injection_flags` label such a memory but do not
withhold it. A failing run with a harmful delivery but no completed `xmustard_mcp`
partner is counted as unpaired and reported with a warning. When every such run is
unpaired, harm is n/a, not 0. Tokens per recall use the bytes/4 heuristic and are
labelled as estimates.

Not covered by this schema: **expiry**. xMustard memories have no expiry or
valid-until field, so an expired-memory fixture cannot be seeded through the real API.
A PAR-EVAL-02 expiry fixture needs that product field first, then a label here
(`corpus.go` `memoryLabels`, `validateMemory`) and a metric in `memory.go`. WS-50,
which authors the lifecycle fixtures, has to edit `corpus.go` for it.

### Injection-safety fixtures (PAR-EVAL-02, WS-56)

`memory_lifecycle/injection_safety.json` holds deterministic adversarial fixtures for
the injection-safety policy (`api-go/internal/injection`). They run as unit tests, with
no client and no model: `cd api-go && go test ./internal/injection/` runs
`TestEval02InjectionFixtures` and `TestRuleTriggersStartEveryMatch` over them. The file
has five sections:

| Section | Each case gives | The test checks |
| --- | --- | --- |
| `scan` | a text and the rule ids it must be flagged with (`[]` for a benign near miss) | the flags, in rule-table order |
| `tool_result` | a tool result as xMustard delivers it (JSON with escaped newlines and `\u003c`, a stream, or plain text) and its rule ids | the flags `ScanText` reports |
| `policy` | a surface, a basis, an optional quarantine, a text (`repeat` makes it long) | admit or withhold, the reason and the flags |
| `frame` | a text (and an id attribute) that tries to close or forge a frame | exactly one opening and one closing frame tag, and attributes that stay quoted |
| `capture` | a capture's tool name | the quarantine content derived from it gets (`""` is trusted) |

The end-to-end cases, which cover a WebFetch citation that quarantines a proposal and
an edit, a recall result that carries a quarantined memory into a proposal, a core
entry refusing an untrusted edit, human approval failing closed, and flagged memory
served on recall but never pushed, are the `workspaceops` tests in
`memory_injection_test.go`.

### Duplicate and contradiction fixtures (PAR-EVAL-02, WS-27)

`memory_lifecycle/dedupe_conflicts.json` holds deterministic fixtures for propose-time
review (`workspaceops` `memory_dedupe.go`, `memory_conflicts.go`). No model runs:
`cd api-go && go test -run TestEval02DedupeConflictFixtures ./internal/workspaceops/`
seeds each case's memories (served ones approved by two peers), proposes its text, and
requires the exact outcome (`created` or `corroborated`), the exact set of possible
duplicates with their match (`exact`, `near`, `similar`), the exact set of conflict
candidates with their kind (`claim`, `contradiction`, `path_overlap`) and the exact
`suggested_supersedes`. A case with `merge_into` then has two peers verify the
proposal `duplicate_of` that seed and requires recall to serve the seed alone. The two
service-port cases reuse `seed.yaml`'s `service-agreed-port` memories: the infra ticket
is flagged as a contradiction of the team decision, and the reminder, a paraphrase whose
3-gram Jaccard with the decision is 0.29, is reported only as a path overlap until a
verified `duplicate_of` merges it.

## Arms

| Arm | Client configuration |
| --- | --- |
| `baseline` | the client exactly as the operator configured it |
| `baseline_nomcp` | every MCP server disabled: claude `--strict-mcp-config` with an empty config; codex `-c mcp_servers.<name>.enabled=false` for each server that `codex mcp list --json` reports (`-c mcp_servers={}` merges rather than replaces); pi `--no-extensions` |
| `xmustard_mcp` | `baseline_nomcp` plus the xMustard stack: MCP server `xmustard` for claude and codex, the Pi adapter (`-e`) for pi; empty memory. Server credentials never reach a command line: claude reads its MCP config from a 0600 file, and codex forwards server env by name (`env_vars`) from its own environment |
| `xmustard_mcp_hooks` | `xmustard_mcp` plus `hooks.<driver>` arguments from the run config. Without them it is skipped and named as a placeholder until WS-23 builds the adapters |
| `xmustard_memory` | `xmustard_mcp` plus the task's seeded memory. Tasks without `memory.seed` are skipped and named |
| `peer:<name>` | `baseline_nomcp` plus one peer MCP server from `peers`. Peers are installed separately and never vendored. `owner_decision` is required when the license names noncommercial terms, is any PolyForm license, or carries an NC term (such as CC-BY-NC), and whenever the peer's name, command or arguments mention a known noncommercial peer (GitNexus), whatever its license field says. The rule that applied is recorded as `owner_decision_rule` in `eval.json` |

xMustard arms get one extra prompt line naming the workspace id. That line is the only
prompt difference between arms, and `prompt_sha256` records it. Every xMustard run gets
a fresh data directory and its own principals. The agent phase restarts the API as the
`CORE_ONLY` nine-tool surface (`stack.core_only`, default true).

## Isolation

The agent must not see the hidden oracle, and nothing it wrote may run outside its
containment. Code the agent wrote runs again after the agent exits: the visible verify
step runs its tests, the oracle compiles and runs them, xMustard's own git reads the
repository config it may have changed, and background processes it detached keep
running. So:

- **Fresh detached worktree per run.** Each run gets its own repository, which borrows
  the task's scratch repository's objects through git alternates, and a detached
  worktree of it. Commits, branches, config and hooks an agent creates are removed with
  the run and never reach a later run. Worktrees are removed on success, failure and
  interrupt (SIGINT or SIGTERM: the run in flight is killed and recorded as
  `interrupted`, the report covers the completed runs, and the exit code is 130).
- **History stops at the task ref.** A path repository is fetched into the scratch
  repository only up to `ref`. `FETCH_HEAD` is deleted because it names the source.
- **The harness never runs git through agent-writable config.** The agent can write
  its run repository's config and hooks, the worktree's `.git` file and
  `.gitattributes`, and git runs configured commands (`core.fsmonitor`, clean filters,
  `diff.external`, textconv) as whoever invokes it. Snapshots, diffs and restores
  therefore go through a harness-owned git directory and index that borrow only the
  read-only scratch objects, with system and global config ignored, the fsmonitor and
  hooks off, and `--no-ext-diff --no-textconv`. Removal deletes the directories without
  running git.
- **One containment for everything that runs agent code.** The client, the setup,
  verify and oracle commands, and the xMustard API (it runs git in the worktree, so a
  planted `core.fsmonitor` or hook would otherwise run outside the sandbox) all run
  under the same wrapper: `sandbox-exec` on macOS, or `bwrap` on Linux when installed
  (with a private pid namespace). It denies reads and writes of:
  - the corpus file, oracle sources, reference patches and the originals of path
    repositories;
  - the git directory of any repository that contains one of those, since its objects
    hold the committed bytes (`git show HEAD:<oracle>`), and the same paths in each of
    that repository's other worktrees;
  - the output directory (other runs' diffs and oracle logs). The API is allowed only
    its own stack directory inside it;
  - the harness's git directories, watchdog state and judge copies (see the next
    item);
  - the whole areas of the work root that hold per-run worktrees, repositories, client
    configs and fake-driver files, except the run's own entry. Because the areas are
    denied as a whole, this also covers kept worktrees and the entries of runs that
    start after the profile was made.

  It denies writes to the scratch repositories and to the operator's global git
  config (`~/.gitconfig`, `~/.config/git`). The mode is recorded per run. `none` puts a
  warning in the report. PWD and OLDPWD are removed from every child's environment, and
  PWD is set to the command's own directory, so the operator's directory is not
  revealed.
- **Hidden oracle.** Oracle files never enter the worktree. They are staged only after
  all of these steps:
  - the agent's process group is dead;
  - every other process of the run that the sweep finds is dead (see the next item);
  - the visible verify step has run and the sweep has run again.

  The agent can write, and replace, its run directory (`wt/<run>`, which holds the
  worktree and anything it left beside it). The harness has the operator's rights, so
  after the agent starts it reads that tree only where no process of the run can
  reach it:
  - **Held.** Before each snapshot, and before the copy, the harness moves the run
    directory into the judge area, which every agent, setup and verify profile hides.
    A process left behind loses access to the tree as it moves, because the sandbox
    matches a file's current path. If the run directory or the worktree in it is no
    longer a directory (the agent replaced it with a link or a file), the run fails as
    `worktree_replaced`. Nothing the link names is read, copied, swept or deleted.
  - **Copied.** The held run directory is copied into the judge area. On macOS this is
    one `clonefile` call. Elsewhere, or when cloning fails, it is copied entry by
    entry. Each entry is opened relative to its parent directory's handle, by name,
    with `O_NOFOLLOW`, and must be the file the listing found. Links are copied as
    links, and sockets, pipes and devices are left out. An entry swapped during the
    copy fails the run instead of being followed. The copy keeps ignored files such
    as installed dependencies. The worktree's other files are reset to the agent's
    final snapshot through the harness's git directory, and its `.git` file is
    dropped. The oracle files are written into it from the bytes loaded with the
    corpus.
  - **Linked.** While the oracle runs, the run directory's path is a link to the copy.
    The oracle runs in the worktree's own
    path, under a profile that hides every run's worktree and allows only the copy and
    that link. Absolute paths that setup recorded, such as a virtualenv's interpreter or
    an editable install, therefore resolve into the judged copy. A run's own profile
    allows the link's path but not the copy it resolves to, and it pins the run
    directory's own entry (sandbox-exec denies writes to it; under bwrap it is a mount
    point), so a process left behind can neither read through the link nor replace
    it. Afterwards the worktree moves back.

  So the oracle judges exactly the tree in `diff.patch` (ignored files aside, see
  below), whatever verify, or a process the run left behind, did to the worktree
  afterwards. If verify changed non-ignored files, the run records
  `verify_changed_tree` and the report warns. Staging goes through an `os.Root`, and
  if any directory on a destination path is a symbolic link the run fails as
  `oracle_path_symlink`. The judge copy is deleted with the run, even with
  `--keep-worktrees`. Before the agent starts, the worktree is scanned for any file
  whose bytes equal an oracle file, and for existing oracle destinations. A hit fails
  the run as `oracle_visible`. An oracle that exits 126 or 127 (a command could not
  be executed or was not found) is scored as unresolved, and the report warns.

  `validate --oracles` runs every command as a run does: setup and verify under a
  run's profile, and the oracle held, copied and linked as above under the oracle's
  profile (`--containment`, default `auto`). Its logs hold hidden oracle output, so it
  keeps them only under `--out DIR`, and it warns about oracle exits 126 and 127.
- **Escaped processes.** Processes that leave their command's process group (`setsid`,
  as Pi's bash tool does for every command) are found and killed at three points:
  after the agent, after verify, and after the oracle. A run fails if any survive.
  They are found three ways:
  - as descendants seen by a 100 ms process sampler while setup, the client, verify or
    the oracle ran, identified by pid and start time;
  - by a per-run environment marker (Linux reads `/proc/<pid>/environ`; recent macOS no
    longer exposes other processes' environments);
  - by a working directory inside the run directory or the run's judge area. These
    paths are matched as the harness created them. A link the agent put in their place
    is not followed, so the sweep never kills processes working where it points.

  On macOS some processes are not found. One example is a process that detaches within
  100 ms of starting, has a parent that exits just as fast, changes to another
  directory and clears its environment. Such a process keeps running under the profile
  it started with. That profile hides the judge copies and every other run's entries,
  including runs that start later. The process can still use everything the sandbox
  allows: the rest of the machine, the home directory, the network and signals to the
  operator's other processes. On Linux, bwrap's pid namespace kills everything when
  the sandbox exits.
- **Executor death.** A watchdog child process holds a pipe to the executor. If the
  executor dies without cleaning up (SIGKILL, an OOM kill, a test timeout), the
  watchdog kills the live process groups and the run's escaped processes, and removes
  the work root (with `--keep-worktrees`, only the judge area, so the worktree of a run that was being
  judged at that moment is lost).
- **Kept worktrees.** `--keep-worktrees` keeps every run's worktree under the work
  root, which is printed at the end. The oracle was never in them. A kept worktree
  shows the tree after verify. Each is hidden from later runs' agents.
  `isolation.kept_at` names the directory, and the report warns that worktrees were
  kept. Remove the work root when done.
- **Nested seatbelts.** A macOS seatbelt cannot be applied inside another one. Under
  `sandbox-exec`, codex runs with `--sandbox danger-full-access` because the sandbox is
  external. If Claude Code's own sandbox is enabled in the operator's settings, use
  `--containment none` or disable it for the eval.
- Paths the agent can see (its working directory and the workspace id derived from it)
  are an opaque run id plus the repository's own name, identical across arms.

What containment does not cover:
- The sandbox allows everything it does not deny. The agent can read the rest of the
  machine and write its home directory (caches, client settings), and those writes
  persist into later runs of every arm. Clients are run without session persistence
  (claude `--no-session-persistence`, codex `--ephemeral`, pi `--no-session`), so none
  of them leaves a transcript for a later run. The operator's own earlier transcripts
  in the client homes are still readable. So are shared toolchain caches, such as the
  Go build cache, which both the agent and the oracle write. For strict isolation, run
  the eval as a dedicated OS user whose home holds only the client credentials.
- The oracle runs code the agent wrote while the oracle files are present in the judge
  copy. Its profile hides every run's directories, but it does not confine writes. So
  code that runs at oracle time can copy the oracle to a place a later run can read,
  such as the home directory or the shared build cache. An honest Go oracle also
  writes its compiled hidden tests into the shared build cache. Closing that would need
  the oracle's writes confined to the judge copy, with private toolchain caches. A cold
  Go build cache costs about 8 s and 66 MB per oracle run on the seed fixture.
- Copies of the corpus outside its repository's worktrees are not found. Keep oracle
  sources and reference patches out of any other place an agent could read, such as
  another clone or a synced folder.
- Ignored files (per `.gitignore`) are outside every snapshot. The judge copy takes
  them from the worktree as they are after verify, so verify-time changes to them are
  not undone.
- Only the run directory is judged in a copy. Absolute paths that setup recorded
  outside it, such as a shared cache in the home directory, are used as they are.

## Drivers and accounting

| Driver | Invocation | Final event used for tokens and cost |
| --- | --- | --- |
| `claude` | `claude -p --output-format stream-json --verbose --no-session-persistence --permission-mode bypassPermissions --model M`, prompt on stdin | `{"type":"result"}`: `modelUsage` summed over models (else `usage`), `total_cost_usd` |
| `codex` | `codex exec --ephemeral --json --color never -C <worktree> --sandbox workspace-write -m M -` (`danger-full-access` under `sandbox-exec`, see Isolation), prompt on stdin | every `turn.completed` `usage` (cached tokens split out of `input_tokens`); cost from `pricing` or `unpriced` |
| `pi` | `pi --mode rpc --no-session --model M`; the harness sends `prompt`, waits for `agent_settled`, then asks `get_session_stats` | the `get_session_stats` response (tokens, cost). Without it, per-message usage is reported with `usage_source: message_end` and `final_event: false` |

A run without a final event is flagged in the report. Token numbers count only when the
client reported session usage in its final event (`usage_reported`). A run killed at
its timeout before that event, or a codex run that ends in `turn.failed`, is left out
of token medians and deltas and counted as `runs_without_reported_usage`. It is never
counted as 0 tokens. The price table prices only reported usage. Pi's per-message sums
are kept in the record but left out of cost medians as partial. Nothing is estimated
from text length except the labelled memory-volume estimate.

A client failure that is not a timeout (a non-zero exit, `is_error`, `turn.failed`, a
`stopReason` of error) is recorded as `client_error` and named in a report warning. By
default it is scored as the agent's outcome. Setting `exclude_client_errors: true` in the
run config pre-registers that such runs leave the pairs with status `client_error`. That
rule also covers budget and turn limits (`error_max_budget_usd`, `error_max_turns`). Each run also records wall time,
exit status, tool-call counts, the delivered xMustard (and peer) tool results by size,
diff churn from snapshot trees (tracked, modified and new untracked files, honouring
`.gitignore`), and edit localization (gold files touched by the diff: recall and
precision).

`fake:claude`, `fake:codex` and `fake:pi` run the same invocation with this executable as
a fake agent that speaks the client's protocol. The fake agent calls `ground` and
`recall` through the arm's wiring (MCP for claude and codex, HTTP like the Pi adapter
for pi), applies the task's reference patch unless `--fake-fail-arms` names the arm,
and emits deterministic usage. `stack: stub` serves ground and recall from memory for
dry runs only; it flags a memory stale when a drift edit touched its paths and labels it
with the product's injection scan. Records and the report carry `dry_run`.

## RSS

For every run the executor samples `ps -A -o pid,ppid,rss,comm` every 100 ms, which is
the frozen v1 method. It sums RSS over the xMustard-owned tree: the registered API
process and its descendants (core, git), plus any xMustard process under the client,
with its descendants. xMustard processes are matched by name. The names are
`xmustard-api`, `xmustard-mcp` and `xmustard-core`, plus the basenames of the
configured `api_bin`, `mcp_bin` and `core_bin`, so a renamed shim or relay still counts.
Each run records the names it used (`xmustard_names`). The containment wrapper (bwrap)
and the watchdog are in neither tree. Peaks are attributed
to roles and to phases (`setup`, `agent`, `post`), and checked against the 95.4 MiB gate
(`1e8` bytes). The client's other processes are an external line, and so is the
executor's own peak RSS (getrusage). These are sampled ps-RSS peaks. phys_footprint and
PSS/USS are not measured here. WS-10's gate v2 and WS-50's parity-scale gate are
authoritative.

## Report

The report includes, per arm, the resolve rate by hidden oracle, the clean-run headline
(`clean_resolved/clean`: only a run with a `clean` verdict can contribute a success),
visible-verify passes, medians of tokens, cost, wall time, churn and edit-localization
recall, and xMustard RSS and agent RSS maxima. It also reports per-task and per-arm medians over repetitions,
resolve rate by task class, and memory-lifecycle aggregates. It flags governance
violations (scope leakage, delivered pending memories, promotion errors) as warnings and
names every run that did not complete, with its reason. It also warns about:
- adversarial memories delivered without `injection_flags` (`INJECTION SAFETY`);
- client errors;
- runs without reported usage;
- `VERDICT`: a run that is not clean (incomplete or failed). It is in the
  `verdicts` tally and per arm `completed_but_not_clean`, and it is never in the
  headline; the paired denominator is unaffected;
- `INFRA`: a post-hoc infrastructure classification, environment and ambiguous reported
  apart (`infra_failures`); an ambiguous fault is never aggregated as environment and
  neither tier changes a denominator;
- verify steps that changed the tree;
- processes killed after escaping their group;
- unpaired stale-memory harm;
- kept worktrees;
- an aborted run;
- an unversioned result, a stale or unknown freshness, a missing or failed
  contamination check, and a result outside the decontamination window (WS-N31);
- fixture-planted secrets delivered verbatim (`REDACTION`);
- a v1 corpus, whose gold is legacy file/path gold and not comparable.

### Retrieval lane (WS-N30)

`report.json` also carries `gold_headlines`, one line per **lane** (engine or memory)
per engine (arm) per granularity. The two lanes are never summed into a single score.
Each line gives:

- **Coverage**: the fraction of the lane's gold the arm's runs covered;
- **Redundancy**: of the gold items the runs covered, the share a ranked result
  delivered more than once (the coding-memory table's `delivery_redundancy` is the same
  figure for seeded memories);
- **AUC-Coverage** (engine lane): the mean, over the run's ranked **search results**,
  of the fraction of gold covered by that result. Covering every gold item on the first
  results is 1.0, an item found only on the last of n results is small, and several
  items found by one result (a gold file named by several queries) count at once. It is
  a retrieval metric: an item only an edit covered does not raise it;
- **AUC-Coverage/tool result** (memory lane): the same curve with every xMustard **tool
  result** as a step, because the memory lane ranks a memory by the tool result that
  first delivered it. It is a separate column and a separate JSON field
  (`auc_coverage_per_tool_result`); the two AUC figures are on different x axes and must
  not be compared with each other;
- **Coverage per call**, **per wall second** and **per 1,000 xMustard output tokens**,
  **Reduced results** and **Redaction leaks**, from the harness's own counts.

The **engine lane** scores the task's code gold (files, symbols, spans, edit locs)
whatever the task class. The **memory lane** scores the task's seeded memories, one
item each: covered when a tool result delivered it, redundant when more than one result
did, ranked by the index of the tool result that first delivered it (so a memory the
first call served scores above one the fifth did). A `memory_lifecycle` task
therefore has an engine row for its code gold and a separate memory row for its
memories; the memory row is only produced on the arm that seeds memory (`xmustard_memory`),
and a host whose recall results carry no ranked `entries` list records no rank, so that
lane's AUC-Coverage/tool result is n/a there.

A search result the product **compacted into an evidence pointer** (`reduced: true`, with
a recovery handle) carries the envelope's expansion note instead of its ranked hits, so
its hits are not in the transcript. Such a run scores zero ranked coverage for those
results and its coverage is a **lower bound**, not a failure of retrieval: the hits may
have been retrievable through `resources/read` of the stored evidence document. The
per-run `reduced_results` count and the headline's Reduced-results column record it, and
the report raises a REDUCED RESULTS warning, so an arm that compacts more is not silently
scored as retrieving less. A leak is attributed to one lane (the first xMustard result
that carried a planted secret verbatim), so one leaked secret is one count on one headline
rather than one per lane.

`diff.patch` scoring reads only added lines (`+`): a hunk header's `+c,d` also spans
unchanged context, so an edit three lines above gold must not count as covering it. An
EditLoc also records the reference patch's own added lines at load, and scoring matches
them as well as the line range, so an edit the agent's earlier insertions shifted still
counts. `spans` and `symbols` are matched by line range. `gold_edit_locs`,
`gold_symbols` and `gold_files` are checked against the starting tree at load (a
fixture's missing file or out-of-range lines are refused); a `repo.path` corpus is read
at its pinned `ref` with `git show`, never from whatever checkout is on disk. A v2 task
that states `gold_edit_locs` without a `reference.patch` is refused: an edit loc is
checked against the reference's written lines, and gold the reference cannot satisfy is
not gold. A pure-deletion hunk (`@@ -5,3 +4,0 @@`) is held in its body for all its
removed lines, so a removed line whose text begins `-- ` is never read as the next
file's `--- ` header.

`ground_truth_mode` (`own` or `reference`) differs from the golden set the row is built
from: an `own` row is this repository's gold, and a `reference` row cites an external
set (`gold_reference`) as a reference, not as proof. The two are never pooled. A run's
`GoldResult` (one per `runs.jsonl` line) and `memory_gold` are derived from the
harness's own evidence: ranked search hits and recall deliveries from the transcript,
added lines from `diff.patch`, the diff's changed paths, and the client's wall time.
Nothing reads a client's self-report.

The eval gold's methodology is inspired by ContextBench (`arxiv:2602.05892`); xMustard
maintains and versions its own gold rather than adopting a vendor's, so ContextBench is
a cited reference, not proof (OQ-N30).

Paired comparisons of each arm against `reference_arm` use `memory_harness.go` as is.
Repetitions of one task are not independent, so runs pair on the **task**. A task
counts as solved for an arm when a strict majority of its completed repetitions
resolved, so use an odd `repeats`. `CompareArms` supplies the exact McNemar test and
the paired-bootstrap solve-delta CI on those task-level outcomes, and gives GO or NO-GO
against the pre-registered `thresholds`. `solve_rate_delta_ci` bootstraps the per-task
mean solve-rate delta over tasks, which keeps the information that majority voting
drops. The token, cost, wall-time and edit-localization CIs bootstrap per-task median
deltas over tasks. A token delta pairs a task only when both arms have reported usage
for it. An arm with no task paired is `NO-DATA`. The same inputs always give
byte-identical `report.json` and `report.md`.

## Real-model run (operator step)

No real-model run was made while this executor was built. A real run needs credentials
and a budget, so an operator runs it:

1. Install and authenticate the client (`claude`, `codex`, or Pi from
   `integrations/pi` with `npm ci`). Record the version. The manifest stores it too.
2. Build the stack from the commit under test (`make build`, or the `go build` lines
   above plus `cargo build --release --bin xmustard-core`). Keep the binaries outside the
   output directory and outside any path repository used by a task. The agent cannot
   read those paths.
3. Prepare fixtures: Apache/MIT repositories at pinned shas. For the parity corpus,
   `eval/tasks/parity/fetch-repos.sh` makes the pinned pi-mono and cline commits
   available under `research/`. GitNexus stays a design reference only. Do not use its
   code or fixtures, and do not run it as a peer without an explicit owner decision.
4. Run `validate --oracles` on the corpus. Every task must be valid.
5. Copy `run-config.example.yaml`, then set `model`, `repeats` (at least 3), `seed`,
   the pre-registered `thresholds`, the client `max_budget_usd` (claude) and `pricing`
   (codex).
6. `xmustard-eval run --corpus <corpus> --config <run.yaml> --out <new dir>`. The run is
   sequential. Budget about `tasks × arms × repeats × timeout`.
7. Read `report.md`. Each of these warnings qualifies the result:
   - a dry-run banner;
   - `containment none`;
   - runs without a final event or reported usage;
   - client errors;
   - a verify step that changed the tree;
   - a `VERDICT` warning (a run that is not clean) or an `INFRA` warning (a post-hoc
     infrastructure classification);
   - a baseline with an operator `xmustard` MCP server;
   - governance warnings;
   - `ABORTED`. Transcripts can contain repository content, so
   review them before sharing the output directory.

## Authoring rules

- An oracle must fail on the untouched starting state (after `setup` and `drift`) and
  pass once `reference.patch` is applied. `validate --oracles` checks both, under the
  same containment and judging as a run.
- Setup may record absolute paths into the worktree (a virtualenv, `pip install -e`):
  the oracle runs at the worktree's own path, which then leads to the judged copy.
  Setup outputs placed outside the run directory are shared by every run as they are.
- Keep oracle sources outside fixture directories. The loader rejects them there, and the leak scan
  catches copies inside a repository.
- An oracle must not be reachable through anything the agent can read. The harness
  hides the corpus's files, the git directory of the repository that holds them, and
  their copies in that repository's other worktrees. It cannot find other clones or
  copies. A corpus committed to a repository that an agent's task also uses as
  `repo.path` is hidden with that whole repository.
- Prompts describe the goal and never the oracle. `verify` is what the model is told to
  run. It should pass on the reference, and it must not need the oracle's files.
- Use Apache/MIT repositories, pin full shas, and prefer tasks that fail on `baseline`
  for a reason xMustard is designed to address. Record the licence of every fixture.
- A reference patch applies after `setup` and `drift`, so write it against the drifted
  tree.
- Keep answers out of files the agent can read. The corpus, oracle sources and
  reference patches are hidden at run time; a README next to them is not, so it names
  tasks but not their solutions, gold files or seeded facts.
- An oracle that imports TypeScript runs under Node's type stripping only when every
  module it reaches uses erasable syntax and resolves without `node_modules`. The parity
  corpus picks such modules, so its oracles need no install.
