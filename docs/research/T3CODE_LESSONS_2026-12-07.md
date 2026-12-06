# t3code lessons for xMustard — 2026-12-07

Source: t3code main 02373d6957 (2026-12-06), studied read-only; patterns only, no code copied.

State of xMustard described here: main at `f7d495dd`. Open PRs #27 (date-dependent tests), #29 (terminal environment) and #32 (provider run status) address parts of the rows below; those rows are marked. Plan approval stays role-only by owner decision (2026-12-06), so this document does not recommend a human-kind check.

Paths: `t3/…` is relative to `research/t3code/`; `api-go/…`, `rust-core/…`, `scripts/…` are relative to the repository root. xMustard statements come from six read-only studies; the ones marked "re-checked" were opened again while this document was written.

## 1. Summary

- One adapter contract for every external agent CLI. `t3/packages/provider-core/src/server/ProviderAdapter.ts` defines a single `openSession` that returns a turn runtime (`startTurn`, `steerTurn`, `interruptTurn`, `respondToRuntimeRequest`, `resumeThread`, `rollbackThread`) and one normalised event union, whose `turn.terminal` carries a status and a `threadDisposition` of reusable or broken. Capabilities are declared per driver and never emulated.
- Process ownership instead of process matching. `t3/apps/server/src/process/providerProcesses.ts` writes an ownership record per spawned CLI, and a new server kills only survivors whose pid and start time still match a record whose owner is gone. `t3/packages/provider-core/src/server/processGroup.ts` refuses to signal pid 1 or below.
- Startup is a supervised state machine, not a function. `t3/apps/server/src/serverRuntimeStartup.ts` runs ordered, fail-soft phases with named spans; `t3/apps/server/src/httpResponseErrorGuard.ts` answers 503 with migration progress until handlers attach; `t3/apps/server/src/serverActivation.ts` parks background work until the server is committed.
- Ready is not connected, for clients too. `t3/packages/client-runtime/src/rpc/session.ts` completes the session only when the first config snapshot decodes, and `t3/packages/client-runtime/src/connection/supervisor.ts` owns every retry with a published phase and jittered backoff.
- External CLI versions are data. `t3/apps/server/src/provider/model-manifest.json` rates semver ranges per driver as supported, graceful, unsupported or broken, and Codex is re-rated at every app-server handshake.
- Protocol behaviour is replay-tested from recordings. `t3/packages/provider-testing/src/replayTranscript.ts` defines an NDJSON transcript (`expect_outbound`, `emit_inbound`, `runtime_exit`) driven through the real orchestrator by `t3/apps/server/src/orchestration-v2/testkit/ProviderReplayHarness.ts`.
- Security is stated as a model, then enforced in a few places. `t3/SECURITY.md` opens with principals and the boundaries a finding must cross; `t3/apps/server/src/orchestration-v2/RuntimePolicy.ts` maps four runtime modes to each provider's native policy under an admin ceiling that is checked twice.
- Budgets are measured and enforced. `t3/apps/server/src/provider/AgentContextBudget.test.ts` requires exact equality with a committed byte count, and `t3/.github/workflows/agent-context-budget.yml` fails growth over the merge parent without a label.

Where xMustard stands: its own core worker, the eval executor's isolation, the hook route's fail-open budget and the redactor are already sound. The gaps are concentrated in what the three harness shapes need next: readiness and warm state after a restart, any abstraction for driving an external CLI, the stdio relay's read path, child environment hygiene, and tests that depend on the wall clock.

## 2. Harness lessons

### Shape 1: xMustard's own CLI

- Keep the entry shim empty. `t3/apps/server/src/bin.ts` imports almost nothing, installs stdout and stderr error listeners first, answers `--version` from one small module, and dispatches helper modes by dynamic import so a per-tool-call helper never loads the whole CLI.
- Separate "port open" from "usable". `t3/apps/server/src/httpResponseErrorGuard.ts` rejects early requests with 503, `Retry-After` and progress; `t3/apps/server/src/serverRuntimeStartup.ts` queues commands that reach the router and fails them together if startup fails. xMustard's `api-go/cmd/xmustard-api/main.go` builds the handler before listening, so no request hits a missing handler, but `/api/health` reports ok while the store check is still running.
- Publish one connection state. `t3/packages/client-runtime/src/connection/model.ts` exposes phase (available, offline, connecting, backoff, connected, blocked), stage (preparing, opening, synchronizing), attempt and generation. `t3/packages/client-runtime/src/delayedStatus.ts` hides a spinner for the first 400 ms so fast work never flashes.
- Retry only what is safe. `t3/packages/client-runtime/src/connection/supervisor.ts` retries with jittered exponential backoff from 1 s to 300 s, resets only after 30 s connected, and parks blocked errors (auth, configuration, unsupported) until an explicit wake.
- Negotiate, do not assume. `t3/packages/contracts/src/environment.ts` carries a protocol version and optional capability booleans; the server answers 426 on a mismatch and old clients simply omit a capability.
- Carry a machine-readable cause. `t3/apps/server/src/cloud/servicePreflight.ts` returns a closed failure set with exact repair commands. xMustard's relay collapses every transport failure into `-32603` "API unreachable".
- Measure time to ready. `t3/scripts/metrics/server/server-metrics.ts` records `readyMs` first, races the wait against process exit, and gates comparisons on an A/A noise floor.

### Shape 2: driving Codex, Claude Code, OpenCode and Pi as workers

- One contract, many drivers. `t3/packages/provider-core/src/server/driver.ts` defines a driver (kind, config schema, `create`), and `t3/apps/server/src/provider/ProviderInstanceRegistry.ts` reconciles instances so a bad config becomes an unavailable entry with a reason, not a crash. Two instances of one driver must share no mutable state.
- Normalise events and classify failures. `t3/packages/provider-core/src/server/ProviderAdapter.ts` emits one event union; the terminal event says whether the process can be reused. xMustard's `api-go/cmd/xmustard-eval/drivers.go` parses raw client event names straight into a transcript with no failure class or retryable flag.
- Interrupt over the protocol, kill only on a deadline. `t3/apps/server/src/orchestration-v2/ProviderSessionManager.ts` enforces a 15 s interrupt timeout and a 2 minute idle release; `t3/packages/provider-acp/src/server/AcpSessionRuntime.ts` waits for the prompt to be written before delivering a cancel, because agents drop an earlier one.
- Approvals are runtime requests answered with the worker's own option id. `t3/packages/provider-acp/src/server/clientPolicy.ts` computes allow, ask or deny from changed paths, treats anything unresolved as unknown and never auto-approves it. A request from an earlier generation is answered cancelled, not ignored.
- Recover before admitting new work. `t3/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts` rewinds runs the provider never accepted, resends unattended prompts at most three times, and expires pending requests with a reason.
- A runtime mode with a ceiling. `t3/apps/server/src/orchestration-v2/RuntimePolicy.ts` maps approval-required, auto-accept-edits, auto and full-access to each provider's native settings; an unsupported mode falls back to the strictest, and an admin ceiling is checked at dispatch and again when the session opens.
- Checkpoint through a private index. `t3/apps/server/src/vcs/GitVcsDriver.ts` captures after each turn into hidden refs using a scratch index and a private object directory, publishing the ref last; `t3/apps/server/src/orchestration-v2/CheckpointRestoreSafety.ts` refuses a restore into a checkout another live thread may share.
- Give the child only what it needs. `t3/apps/server/src/provider/Drivers/ClaudeHome.ts` deletes the twelve inherited `CLAUDE_*` session variables so a spawned `claude` does not act as part of the launching session; `t3/apps/server/src/vcs/VcsProcess.ts` unsets inherited Git repository selectors.
- Secrets by reference. `t3/apps/server/src/secrets/SecretRequests.ts` hands an agent a one-use HMAC-derived ref or a 0600 file path, never a value in the transcript.
- Test with recordings. `t3/packages/provider-testing/src/replayGate.ts` provides labelled holds so a test can assert at an exact interleaving, and `releaseAll` on finalizer means a failed assertion cannot hang.

### Shape 3: eval

- Cases are typed data. `t3/evals/README.md` requires each case to be bad, guard or control, to cite a real incident, and to fail on the old text and pass on the new.
- Grade with plain logic that is itself tested. `t3/evals/mcp-tool-use/secret-grading.test.ts` unit-tests the grader without a model; `t3/evals/mcp-tool-use/regrade.ts` re-scores saved results so a grader change needs no paid rerun.
- Import the text under test from source. `t3/evals/mcp-tool-use/run.ts` builds requests from the checkout's own tool descriptions and schemas, and `t3/evals/mcp-tool-use/trim-capture.ts` reduces a real harness capture to what the run reads, stripping user data.
- An errored sample is not a pass or a fail. `t3/evals/mcp-tool-use/README.md` keeps error rows out of pass rates while their tokens still count toward cost.
- Prove on base. `t3/scripts/prove-scenario.ts` runs one scenario on base and head and exits 0 only when it fails on base and passes on head, with distinct exit codes for "could not run".
- Recovery is a table. `t3/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.test.ts` enumerates every run state and requires an expected outcome for each.

## 3. Loading and lifecycle lessons for xMustard now

1. Add a readiness signal. `/api/health` answers ok from the first request while the governance store check still runs in a goroutine started after `Serve` (`api-go/cmd/xmustard-api/main.go`). A memory, recall, ground or MCP call in that window waits on the package-wide store mutex for the whole check, with no 503 and no progress. Report store state (pending, ok, fault), core resolution and per-root index state in health, and answer with 503 plus `Retry-After` until the store is ready.
2. Recognise a warm index after a restart. Per-root index state lives in a process-local map, so after every restart the first graph read of each root waits up to `codeIndexFirstWait = 30 * time.Second` (`api-go/internal/workspaceops/code_index.go:55`, re-checked) even when the on-disk index is current. Ask the core for its stamped identity with the cheap stats read, and prewarm each registered root off the request path once the listener is up.
3. Resolve the core once, at startup. `coreInvocation` re-runs the env, PATH, release and cargo chain on every call and logs nothing (`api-go/internal/rustcore/root.go`). With no built binary it falls back to `cargo run`, which can compile for minutes inside `coreCallTimeout = 120 * time.Second` (`root.go:21`, re-checked). Log the resolved path and its source, refuse eval runs on a cargo fallback, and check the worker protocol at startup.
4. Log the phases. Only `CheckMS` is measured today. Record time to listen, store ready, first core handshake and first index stamp per root, and add a startup gate script in the style of `t3/scripts/metrics/server/server-metrics.ts`.
5. Reconcile in-flight work before accepting new work. Shutdown persists and reaps runs; startup does nothing with runs a crash left running. Mark them interrupted with a recovery record, as `t3/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts` does inside its ordered startup block.
6. Make shutdown graceful at every kill site. `api-go/internal/rustcore/kill_unix.go:31` sends SIGKILL to the group immediately (re-checked), while the eval executor's `killGroup` does SIGTERM, poll, then SIGKILL. A worker told to cancel mid-write deserves the ladder.
7. Make the relay survive a restart end to end. It retries a refused connect (`rust-core/src/bin/xmustard-relay.rs:649`, re-checked) but does not retry a 503 from admission, has no read deadline on a response stream, and emits nothing when a stream is cut without a response.
8. Fix the clock-dependent tests before anything else. Session-import fixtures pin September 2026 dates against a 90-day horizon; `importNow` is pinned in one test (`api-go/internal/workspaceops/transcripts_test.go:304`, re-checked) and the grounding map records nine failures at f7d495dd that were not rerun for this document.

## 4. Edge-case test matrix

Status words: **Gap** (nothing handles it), **Partial** (some path handles it), **Handled** (a test or a guard exists), **N/A yet** (needs a component that does not exist).

### Startup and readiness

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Startup | Request arrives after the port opens, before the store check ends | 503 with `Retry-After` and migration progress; reject handlers remove themselves when the real handler attaches (`t3/apps/server/src/httpResponseErrorGuard.ts`) | Gap: health ok, memory calls block on the store mutex (`api-go/internal/workspaceops/memory_store.go`) | Seed a large `governance.db`; call `recall` inside the check window; expect 503 with `Retry-After` or an immediate answer |
| Startup | First graph read after an API restart | Cold open measured on a scrubbed real database (`t3/scripts/metrics/server/server-metrics.ts`) | Gap: first read per root waits up to 30 s (`code_index.go:55`) | Restart the API on an indexed fixture; assert the warm index is recognised and the first `ground` is fast |
| Startup | Core binary missing, stale, or only `cargo run` possible | Installed means the binary exists and its sentinel names the version; a missing selection is an error (`t3/apps/server/src/serviceLauncher.ts`) | Gap: silent cargo fallback inside 120 s (`rustcore/root.go:21`) | Point `XMUSTARD_CORE_BIN` at a missing path; expect a startup log line and a health value, not a per-call timeout |
| Startup | Core protocol or build revision differs from the Go side | Preflight compares launcher protocol and migration head (`t3/apps/server/src/cloud/servicePreflight.ts`) | Gap: `workerProtocol = 1` is never checked at start | Start with an older core; expect a warning and `core: stale` in health |
| Startup | Service manager gives a minimal PATH | Login shell read with a 5 s timeout, fallbacks, PATH never removed (`t3/apps/server/src/os-jank.ts`) | Gap: core looked up on PATH per call (`rustcore/root.go`) | Assert the daemon unit environment contains `XMUSTARD_CORE_BIN` after `ops setup` |
| Startup | Startup phase timing | `server.startup.<phase>` spans (`t3/apps/server/src/serverRuntimeStartup.ts`) | Gap: only `CheckMS` | Startup gate script fails when time to ready grows past a noise floor |
| Startup | An optional startup step fails | Each caught and downgraded to a log line (`t3/apps/server/src/serverRuntimeStartup.ts`) | Handled for the store only (`api-go/cmd/xmustard-api/daemon_lifecycle.go`) | A failing prewarm does not block ready |
| Startup | Slow start seen from a client | 15 s connect plus 75 s sync budget per route, stage reported (`t3/packages/client-runtime/src/rpc/session.ts`) | Gap: the shim's 2 s posture lookup fails on a cold start (`api-go/internal/mcpserver/server.go`) | Slow store behind the shim; `tools/list` still succeeds |
| Startup | Restart loop rescans background maintenance | Versioned compaction stamp, first delay clamped (`t3/apps/server/src/persistence/DatabaseStorage.ts`) | Not checked (`api-go/internal/govstore/retention.go`) | Restart five times; assert no sweep before the interval |
| Startup | Port taken by a foreign process | Automatic port; the real port is published (`t3/apps/server/src/cli/automaticPort.ts`) | Partial: exits 1 and the service manager loops | Occupy 8042; expect one clear error line and no tight restart loop |
| Startup | Non-loopback bind without auth or TLS | Policy checked before the socket is bound (`t3/apps/server/src/server.ts`) | Handled: `validateStartup` runs before lock and bind (`api-go/cmd/xmustard-api/main.go`) | Add the socket-activated address case |
| Startup | Two servers race for one home | Kernel lock, exit code 78 so supervisors stop (`t3/apps/server/src/serverOwnership.ts`) | Handled on Unix (`api_lock_unix.go`); a no-op on other platforms (`api_lock_other.go:24`, re-checked) | Build-tagged test: a second lock returns `errAPIAlreadyRunning` |
| Startup | Owner is SIGKILLed, lock and record left behind | Lock released by the OS; record trusted only with a live pid and matching start time (`t3/apps/server/src/serverRuntimeState.ts`) | Partial: flock is released; `api.owner` is left stale | SIGKILL the API, restart, assert the record is rewritten |
| Startup | Recorded pid was reused | Start time compared with a 1 s tolerance (`t3/apps/server/src/legacyServerOwner.ts`) | Partial: start time is a constant where no reader exists (`procstart_other.go`) | Unit test for the pid plus start time compare |
| Startup | Parent launcher dies | ppid polled every 2 s, force exit after 5 s (`t3/apps/server/src/launcherWatch.ts`) | Partial: the shim has a ppid watch; the relay has none | Kill the relay's parent; assert it exits within a bound |

### Store and migrations

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Store | A migration takes minutes | One transaction per migration; progress shown in the 503 body (`t3/apps/server/src/persistence/Migrations.ts`) | Gap: all steps in one transaction, no progress (`api-go/internal/govstore/migrate.go`) | Two pending steps, interrupt after the first; assert only the second runs |
| Store | Killed mid-migration | The ledger keeps finished steps (`t3/apps/server/src/persistence/Migrations.ts`) | Partial: rolls back and repeats; correct but repeated work | Crash between steps after the per-step change |
| Store | Database written by a newer build | Preflight names the unknown migrations (`t3/apps/server/src/cloud/servicePreflight.ts`) | Partial: refused at open; no check before a restart on a new binary | `ops setup` refuses when the binary's schema version is lower than the file's |
| Store | Corrupt or non-SQLite file | Rewritten to name the files to move aside (`t3/apps/server/src/persistence/Sqlite.ts`) | Handled: `StoreCorrupt` with restore advice (`memory_store_health.go`) | Existing tests cover it |
| Store | Disk nearly full | Refuses under 64 MiB free, rechecked every 30 s (`t3/apps/server/src/serviceLauncher.ts`) | Not present in the startup path read | Data directory on a full volume; expect a refusal before any migration |
| Store | A CLI migrates while the API runs | Refuses with "database was not changed" (`t3/apps/server/src/persistence/Sqlite.ts`) | Partial: SQLite serialisation only | A newer ops binary against a running API; expect a refusal |
| Store | Read-only CLI call takes the write lock | Commit log only (server #37564; source not opened) | Not checked for `xmustard-ops` | Assert `ops status` on a current schema opens no write transaction |

### Upgrade and restart

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Restart | New binary fails after the old one stopped | Snapshot, trial start, commit or rollback (`t3/apps/server/src/serviceLauncher.ts`; `t3/docs/internals/07_server-updates.md`) | Gap | Start a failing binary as a trial; the old binary keeps serving |
| Restart | Clients connected during a restart | 95 s keep-alive, 20 s heartbeat, reconnect storm scenario (`t3/apps/server/src/socketHeartbeat.ts`; `t3/scripts/metrics/server/server-metrics.ts`) | Partial: systemd socket holds on Linux; launchd refuses; the relay retries a refused connect | 16 relay clients across a restart; every call completes |
| Restart | Running turns when the server stops | `t3 up` asks first; the stop path runs reconciliation (`t3/apps/server/src/cli/up.ts`) | Partial: SIGTERM drains and reaps; nothing on startup | SIGKILL the API mid-run; the next start marks the run interrupted |
| Restart | A crash-looping binary | Start limits on the service; the launcher idles and probes | Partial: systemd start limit only; launchd has no burst limit | Record consecutive crash restarts in health |

### Worker process lifecycle (shape 2)

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Worker | Stop before the agent registers the prompt | Cancel waits for the prompt, 15 s bound; `fx_early_stop` fixture (`t3/apps/server/src/orchestration-v2/ProviderSessionManager.ts`) | Gap: the only cancel is killing the group | Interrupt a fake agent at once; the next turn still runs in the same session |
| Worker | Agent ignores SIGTERM | Force-kill 1 to 5 s after SIGTERM (`t3/packages/provider-acp/src/server/AcpSessionRuntime.ts`) | Partial: eval escalates after 3 s; `KillProcessTree` sends SIGKILL at once (`rustcore/kill_unix.go:31`) | Fake agent that traps SIGTERM; assert its flush completes before the kill |
| Worker | API crashes, workers and detached children survive | Ownership record per CLI; never argv matching (`t3/apps/server/src/process/providerProcesses.ts`) | Partial: shims by comm name; eval per-run marker only | SIGKILL the API with a live fake worker; the next start kills only a matching identity |
| Worker | Tool command calls setsid | Optional cgroup lease; polled ledger (`t3/packages/provider-acp/src/server/AcpSessionRuntime.ts`) | Handled in eval by env marker; documented macOS limit | Existing isolation tests |
| Worker | pid recycled between observe and signal | pid plus start time everywhere (`t3/packages/provider-core/src/server/processGroup.ts`) | Partial: `KillProcessTree` relies on the group id | Unit test for an identity helper |
| Worker | Child keeps stdout open after the agent exits | Spawned detached; exit code raced for 250 ms (`t3/packages/provider-pi/src/server/rpc.ts`) | Partial: `WaitDelay` 2 s bounds the wait but loses the diagnosis | Fake agent whose child outlives it; assert the exit code is reported |
| Worker | Oversized or malformed output line | Record capped, only the length logged (`t3/packages/provider-pi/src/server/rpc.ts`) | Partial: `eachJSONLine` grows with `ReadBytes` | Emit a 5 MiB line; assert it is counted and memory stays bounded |
| Worker | U+2028 or a split multi-byte character in a chunk | Frames on LF itself (`t3/packages/provider-pi/src/server/rpc.ts`) | Handled in Go and in the Pi harness | Emit a multi-byte character across two writes |
| Worker | Transcript ends mid-line | Unterminated tail still parsed (`t3/packages/effect-codex-app-server/src/protocol.ts`) | Not checked | Transcript ending mid-JSON; expect an explicit partial end state |
| Worker | Background work outlives its turn | `background_work` events keep the session alive (`t3/packages/provider-core/src/server/ProviderAdapter.ts`) | N/A yet | Fake agent starts a background sleep after its final event |
| Worker | Agent works outside any turn | Session error and process terminated (`t3/packages/provider-pi/src/server/adapter.ts`) | N/A yet | Fake agent emits a tool call before any prompt |
| Worker | Agent exits mid-turn | Typed process-exited error with a sanitized stderr tail (`t3/packages/effect-codex-app-server/src/_internal/stdio.ts`) | Partial: `clientError` keeps 200 bytes; the worker error is an untyped string (`rustcore/worker.go`) | Fake agent exits 137 mid-stream; assert the class is `process_exited` |
| Worker | Exit before initialize | Reported as process exited, not EPIPE (`t3/packages/effect-codex-app-server/src/protocol.ts`) | Partial: handshake failure backs off, untyped | A worker binary that exits at once |
| Worker | Usage limit or a 413 | `usage_limit` with a reset time; 413 not retryable (`t3/apps/server/src/orchestration-v2/Adapters/CodexAdapterV2.ts`) | Gap: error text only | Fake agent emits a rate-limit error; assert class and retryable flag |
| Worker | Shared process hangs | Request deadline, then retire and refuse later work (`t3/apps/server/src/orchestration-v2/Adapters/CodexAdapterV2.ts`) | Partial: the core worker has abandon and retire; nothing for an external CLI | Fake agent accepts the prompt then stays silent; assert retirement after the deadline |
| Worker | A tool is still running after the answer | Post-settle hold expires after a quiet period (`t3/packages/provider-acp/src/server/adapter.ts`) | N/A yet | Turn finalises after the quiet period with a command still running |
| Worker | Two accounts of one CLI | Instances with isolated state; an empty secret is unreadable (`t3/apps/server/src/provider/ProviderInstanceRegistry.ts`) | Gap | Two instances with separate config directories; assert nothing is shared |
| Worker | Idle worker | Released after 2 minutes (`t3/apps/server/src/orchestration-v2/ProviderSessionManager.ts`) | Partial: the core worker has an idle timer; external workers do not | Idle timer closes the worker; a resumable session gets longer |
| Worker | Status probes spawn CLIs during startup | The first probe waits for server ready (`t3/packages/provider-core/src/server/managedProvider.ts`) | N/A yet | Startup starts no worker CLI |
| Worker | Settings or models advertised only after open | Wait for advertisement; never send `Default` (`t3/docs/internals/03_providers.md`) | N/A yet | A model switch before advertisement is deferred |
| Worker | Zombie still answers `kill -0` | Process state Z treated as not running (`t3/packages/ssh/src/tunnel.ts`) | Handled: `Wait` before reaped | Existing worker tests |

### Approvals, secrets and recovery

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Approvals | Permission request arrives after its turn settled | Answered cancelled when the generation differs; an unknown id is a protocol error (`t3/packages/provider-acp/src/server/clientPolicy.ts`) | N/A yet; own elicitation fails closed (`api-go/internal/mcpserver/elicitation.go`) | Respond to a resolved request id; expect a protocol error |
| Approvals | Symlinked workspace path | Canonicalised through the nearest existing ancestor (`t3/packages/provider-acp/src/server/clientPolicy.ts`) | Handled for xMustard's own paths (`api-go/internal/safepath/safepath.go`) | Worker reports a path through a symlink; the policy resolves it |
| Approvals | Runtime mode above the admin ceiling | Refused at dispatch and again at session open (`t3/apps/server/src/orchestration-v2/RuntimePolicy.ts`) | Gap: no runtime mode; eval hard-codes `bypassPermissions` (`api-go/cmd/xmustard-eval/drivers.go:152`, re-checked) | Set a ceiling below the run's mode; dispatch is refused with the ceiling named |
| Approvals | Mode unsupported by the installed CLI | Falls back to approval-required (`t3/apps/server/src/orchestration-v2/RuntimePolicy.ts`) | Gap | Driver probe lacks the mode; assert the fallback |
| Approvals | Admin token approves a plan | Approvals bound to a principal and a digest (`t3/docs/internals/04_environment-auth.md`) | By design: the owner decided on 2026-12-06 to keep plan approve/reject and run accept role-only, so an admin token may approve; `docs/SECURITY.md` documents it | Pin it: an admin token's plan approve succeeds and is attributed to that principal |
| Approvals | Pending approval at restart | Expired with a reason (`t3/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts`) | Gap: no approval record | Kill the API with a pending approval; the next start marks it orphaned |
| Recovery | Unattended prompt resent forever | Capped at three resends (`t3/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts`) | Gap | A prompt that crashes the server each time stops at three |
| Recovery | Run left running by a crash | Rewound unless a provider turn proves acceptance (`t3/apps/server/src/orchestration-v2/ProviderRuntimeRecoveryService.ts`) | Gap: `running` rows are not reconciled | Kill -9 mid-run; the next start marks it interrupted |
| Recovery | Provider run outcome | Closed failure union (`t3/packages/effect-codex-app-server/src/errors.ts`) | Gap: only succeeded or failed (`api-go/internal/workspaceops/provider_run.go:94`, re-checked) | Outcome enum exhaustiveness test |
| Secrets | Secret ref reused, expired, foreign | One use, 24 h TTL, project match, delete before return (`t3/apps/server/src/secrets/SecretRequests.ts`) | Gap | Each of the four cases refuses |
| Secrets | Credential sent to a changed URL | Kept secret cleared when the destination changes (`t3/apps/server/src/settingsSecrets.ts`) | Not checked | Change `base_url`; assert the key must be re-entered |
| Secrets | A secret printed on a tool's stderr | Mapped to fixed labels (`t3/packages/tailscale/src/tailscale.ts`) | Partial: the redactor covers known shapes | Unknown key shape in stderr; assert it is labelled, not logged |
| Environment | Daemon started inside a Claude Code session | Twelve `CLAUDE_*` variables deleted (`t3/apps/server/src/provider/Drivers/ClaudeHome.ts`) | Gap: `scrubbedEnv` strips three prefixes (`api-go/cmd/xmustard-eval/corpus.go:680`); the terminal sets no `Env` (`terminal.go:194`) | Set `CLAUDECODE` and `XMUSTARD_AUTH_TOKENS`; assert neither reaches the child |
| Environment | Server started from a Git hook | Six repository selectors unset (`t3/apps/server/src/vcs/VcsProcess.ts`) | Partial: direct `git` calls at `context_packet.go:1968`, `workspace_reads.go:935` and `:958` inherit the environment | Set `GIT_DIR` to another repo; the status read still targets the workspace |
| Environment | Repository config sets `core.fsmonitor` | Pinned off on every call (`t3/apps/server/src/vcs/VcsProcess.ts`) | Partial: same three call sites | Isolation-style test on the API status read |

### Client connection and transport

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Transport | API restarts during a request | Fast retry; subscriptions park until the next session (`t3/packages/client-runtime/src/connection/supervisor.ts`) | Partial: the relay retries a refused connect only (`xmustard-relay.rs:649`); the shim does not retry | Restart the API during `tools/call` through the relay; the call completes |
| Transport | Response stream cut mid-event | "Input stream ended" is a distinct error (`t3/packages/effect-codex-app-server/src/protocol.ts`) | Gap: the relay emits nothing and has no read deadline | Fake endpoint closes mid-SSE; expect `-32603` for the request id |
| Transport | 503 from admission | Blocked and transient classes separated (`t3/packages/client-runtime/src/connection/compatibility.ts`) | Gap: the API sends `Retry-After`; no client honours it | The relay retries a 503 inside the grace period |
| Transport | Proxy drops an idle stream | Heartbeat after 20 s (`t3/apps/server/src/socketHeartbeat.ts`) | Gap: the SSE response for `tools/call` sends nothing until the call ends | Fake proxy cuts at 60 s idle; a longer call survives |
| Transport | One very large message | Split at 48 KiB on UTF-8 boundaries (`t3/packages/shared/src/socketFrameParts.ts`) | Partial: refusal at the 8, 16 and 64 MiB caps | A result just over a cap gets the narrow-the-query message |
| Transport | Fast producer, slow consumer | Ack window; terminal batches of 64 KiB (`t3/apps/server/src/terminal/OutputProtocol.ts`) | Gap: refusal only (8 in flight, 256 hook events, 1024 ledger ops) | A stalled reader; the queue stays bounded |
| Transport | Reconnect storm | Jittered backoff; 20-client scenario (`t3/packages/client-runtime/src/connection/supervisor.ts`) | Partial: session caps of 64 and 16; no storm test | 20 relay clients after a restart |
| Transport | Client and server versions differ | 426 with distinct text for each direction (`t3/packages/contracts/src/environment.ts`) | Gap: only `Mcp-Protocol-Version` is checked (`api-go/internal/mcpserver/streamable.go`) | A relay advertising a newer `xmustard_protocol` gets a blocked state |
| Transport | Host too busy to answer | Last stall sent to the client (`t3/packages/client-runtime/src/connection/hostFreeze.ts`) | Partial: hooks fail open with a counter; health has no stall or latency | Health reports overload and timed-out counts |
| Transport | Header value contains a newline | Credentials checked before use (`t3/packages/effect-codex-app-server/src/errors.ts`) | Gap: the relay writes the token unvalidated | A token containing CR or LF is refused |
| Transport | Hook event during an API restart | Held in an inbox and answered 202 (`t3/infra/relay/src/hooks/HookInboxStore.ts`) | Gap: the hook client exits 0 and the event is lost | A spooled session-end event is drained on the next start |
| Transport | Loading indicator flickers | Hidden for 400 ms, then shown for 400 ms (`t3/packages/client-runtime/src/delayedStatus.ts`) | Gap: no loading-state model | Transition record emitted on every phase change |
| Transport | Failure carries no cause | Closed failure enum with precedence (`t3/packages/client-runtime/src/connection/driver.ts`) | Gap: everything is "API unreachable" | Error data carries reason and hop |

### Git and workspace state

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Workspace | Restore into a checkout another run shares | Refused unless the thread has its own worktree (`t3/apps/server/src/orchestration-v2/CheckpointRestoreSafety.ts`) | Partial: isolated in eval; runs share the workspace root on the API | Two runs on one workspace get separate worktrees |
| Workspace | Killed mid-checkpoint | Private object directory; ref published last (`t3/apps/server/src/vcs/GitVcsDriver.ts`) | Partial: eval only | Kill during a snapshot; assert no ref and no stray index |
| Workspace | LFS clean filter stranded | Private `lfs.storage` (`t3/apps/server/src/vcs/GitVcsDriver.ts`) | Gap | Repository with a clean filter; snapshot completes |
| Workspace | Remove a worktree with `status.showUntrackedFiles=no` | Forced to normal before the dirty check (`t3/apps/server/src/vcs/worktreeRemoval.ts`) | Unsafe on a real checkout: `remove --force --force` then `RemoveAll` (`api-go/cmd/xmustard-eval/worktree.go`) | An untracked file blocks removal |
| Workspace | Locked worktree or git-annex `.git` | Refused with Git's wording (`t3/apps/server/src/vcs/worktreeRemoval.ts`) | Gap | Locked worktree removal is refused |
| Workspace | Run directory replaced by a symlink to `/` | Managed-path shape check (`t3/apps/server/src/worktreesDirectory.ts`) | Handled in eval | Existing isolation tests |
| Workspace | Leftover worktree without its `.git` file | Renamed aside, recreated, restored on failure (`t3/apps/server/src/orchestration-v2/CheckpointRollbackService.ts`) | Partial: an existing path is refused outright | Leftover directory is handled without data loss |
| Workspace | Restore with submodules or sparse checkout | Per-submodule checkpoint (`t3/apps/server/src/vcs/GitVcsDriver.ts`) | Gap: `RestoreTree` has no submodule handling | Repository with a submodule; restore leaves it alone |
| Workspace | Agent-written pre-push hook | Hooks off unless a person approved a digest (`t3/docs/internals/04_environment-auth.md`) | No push path; `hooksPath` pinned off | Add when the harness pushes |
| Workspace | Minimum Git version | Version checked where behaviour differs (`t3/apps/server/src/vcs/GitVcsDriverCore.ts`) | Not checked | Document the floor; test `--end-of-options` handling |

### Testing and CI

| Category | Case | How t3 handles it (file) | xMustard status | Test to add |
|---|---|---|---|---|
| Testing | Fixtures age with the calendar | Test clock; wall-clock reads linted out (`t3/docs/internals/15_testing.md`) | Partial: one test pins `importNow` (`transcripts_test.go:304`); others use literal dates | Guard test: no literal date inside the horizon without a pinned clock |
| Testing | Elapsed-time assertions under load | Lint rules forbid time deltas and per-test timeouts (`t3/docs/internals/15_testing.md`) | Partial: hooks and relay tests assert durations | Replace with counter or event assertions |
| Testing | Race and repeat runs | One file per process; flakes fixed, not retried (`t3/.github/workflows/ci.yml`) | Gap: no `-race`, no `-count` | Nightly `go test -race -count=3 ./...` on the Linux box |
| Testing | Cancelled or skipped job reads green | Terminal `Check` job with `always()` (`t3/.github/workflows/ci.yml`) | Gap: no aggregate job; parity-scale is `continue-on-error` | Workflow assertion that a cancelled job fails the check |
| Testing | Context and payload growth | Measured equals committed; CI blocks growth (`t3/apps/server/src/provider/AgentContextBudget.test.ts`) | Partial: a 1697-byte ceiling, no base comparison | Committed byte counts with exact equality and a base comparison |
| Testing | Wire-size regression | Wire benchmark with per-scenario ceilings (`t3/apps/server/integration/wireTransferBenchmark.integration.test.ts`) | Gap | Counting transport over `/mcp`, a hook route and the relay |
| Testing | A flaky test is skipped and forgotten | Skip needs a quarantine reference (`t3/docs/internals/15_testing.md`) | Partial: reasons in comments, no convention | Policy in AGENTS.md |
| Testing | External CLI changes its event schema | Committed help text; a test fails when the version changes (`t3/evals/mcp-tool-use/agent-device-help.txt`) | Gap: version recorded, never compared | Transcript corpus per client and version |
| Testing | A provider must fail on demand | `runtime_exit` and labelled gates (`t3/packages/provider-testing/src/replayGate.ts`) | Partial: env knobs on the fake agent | Scripted fake-agent steps: hang, garbage, truncate, exit late |
| Testing | Untrusted input to parsers | Every inbound message schema-decoded | Gap: no fuzz or property tests | `testing.F` for mcpserver, redact, gitdiff, anchor; Rust never-panics corpus |
| Testing | macOS-only paths | Multi-platform lanes | Gap: CI is Linux only | A macOS job running `go test` and `cargo test` |
| Testing | E2E scripts drift from CI | One local check mirrors CI (`t3/scripts/check-changed.ts`) | Gap: e2e scripts are wired to no target | `make e2e` and a CI job |
| Testing | Fix proven only on head | `prove-scenario.ts` fails on base, passes on head (`t3/scripts/prove-scenario.ts`) | Gap | `make edge-prove CASE=<id> BASE=origin/main` |
| Testing | Shared-runner noise | A B then B A on one machine; noise floors (`t3/docs/internals/16_performance-regressions.md`) | Partial: same runner, medians; still shared | A/A noise command; nightly full run on the Linux box |
| Testing | Temp directory removal races a Git maintenance process | `maintenance.auto=false`, `gc.auto=0` (`t3/packages/provider-testing/src/replayWorkspace.ts`) | Not checked | Pin Git config for all test repositories |

## 5. Prioritized recommendations

Effort: S is under a day, M is a few days, L is a week or more.

| Priority | Effort | Applies to | Recommendation | xMustard files |
|---|---|---|---|---|
| P0 | S | now | Pin `importNow` in every session-import test, or derive fixture dates from it; add a guard test. (Fixtures: PR #27; the guard test is still open.) | `api-go/internal/workspaceops/transcripts_test.go`, `api-go/cmd/xmustard-api/session_routes_test.go`, `api-go/internal/workspaceops/transcripts.go` |
| P0 | M | now | Add a readiness dimension to health (store pending, ok or fault; core resolution; per-root index state) and answer memory and MCP calls with 503 plus `Retry-After` until the store is ready, or make the store open context-aware per path. | `api-go/cmd/xmustard-api/main.go`, `api-go/cmd/xmustard-api/health_budget.go`, `api-go/internal/workspaceops/memory_store.go`, `api-go/internal/workspaceops/memory_store_health.go` |
| P0 | M | now | Recognise a warm index across restarts with the cheap stats read, then prewarm each registered root off the request path. | `api-go/internal/workspaceops/code_index.go`, `api-go/internal/rustcore/heavy.go`, `api-go/internal/workspaceops/changes.go` |
| P0 | S | now | Resolve the core once at startup, log its path and source, warn on a cargo fallback, and check worker protocol and build revision. | `api-go/internal/rustcore/root.go`, `api-go/internal/rustcore/worker.go`, `rust-core/src/serve.rs` |
| P0 | S | now | (Terminal part: PR #29.) Add one child-environment builder that removes `XMUSTARD_*`, redactor secret hits and inherited `GIT_*` selectors; use it for the terminal, the run launcher and the fallback command path. | `api-go/internal/workspaceops/terminal.go`, `api-go/internal/workspaceops/run_control.go`, `api-go/internal/workspaceops/outcome_commands.go`, `api-go/internal/redact/redact.go` |
| P0 | S | now | Give the relay a per-request read deadline and a response byte cap, and emit `-32603` when a stream ends without a response. | `rust-core/src/bin/xmustard-relay.rs` |
| P0 | M | now | Add an ordered startup phase that marks crash-orphaned runs interrupted, with a recovery record and a per-run retry cap, before MCP tools accept new work. | `api-go/cmd/xmustard-api/main.go`, `api-go/internal/workspaceops/run_control.go`, `api-go/internal/workspaceops/shutdown.go` |
| P0 | M | workers | (Canonical `completed` status: PR #32.) Replace the two-status provider run write with a closed outcome set and route the reply through the redactor. | `api-go/internal/workspaceops/provider_run.go`, `api-go/internal/workspaceops/run_control.go` |
| P0 | L | workers | Add `api-go/internal/worker` with a `WorkerDriver` (kind, config schema, probe, open) and a `Session` (startTurn, steer, interrupt, respondToRequest, resume, snapshot) that emits one normalised event union with a failure class and a thread disposition. Start with Pi over `--mode rpc` and Codex over app-server; leave ACP for later. | `api-go/cmd/xmustard-eval/drivers.go`, `api-go/internal/rustcore/worker.go`, `api-go/internal/redact/` |
| P0 | L | workers | Define one provider-neutral runtime mode on the run, a per-driver mapping table, and `max_runtime_mode` in the startup posture, checked at dispatch and at session open. | `api-go/cmd/xmustard-eval/drivers.go`, `api-go/cmd/xmustard-api/security_middleware.go`, `api-go/internal/workspaceops/runtime_settings.go` |
| P0 | L | workers | Make an approval a run-scoped record bound to a digest of the arguments, answered only on a matching digest, and marked orphaned by restart recovery. | `api-go/cmd/xmustard-api/human_presence.go`, `api-go/internal/workspaceops/human_approval.go`, `api-go/internal/workspaceops/run_control.go` |
| P0 | L | workers | Promote the eval worktree's snapshot and restore into a shared package; capture before each turn through a harness-owned index and refuse a restore into a shared checkout. | `api-go/cmd/xmustard-eval/worktree.go`, `api-go/internal/gitdiff/gitdiff.go` |
| P0 | M | CLI | Define one versioned connection-state record and one retry helper (idempotent GETs and retryable overload only, jittered backoff inside the caller's deadline, never `remember` or `verify`); emit the state from the relay and the shim. | `api-go/internal/mcpserver/backend.go`, `api-go/internal/mcpserver/dispatch.go`, `rust-core/src/bin/xmustard-relay.rs`, `integrations/pi/src/http.ts` |
| P0 | M | eval | Add a recorded-transcript corpus per client and version, a golden `Transcript` table test, and an `xmustard-eval record` subcommand. | `api-go/cmd/xmustard-eval/drivers_test.go`, `api-go/cmd/xmustard-eval/fakeagent.go` |
| P0 | M | eval, now | Add a latency gate on top of the e2e harness (time to health ready, first `ground` cold and warm, hook p50 and p99, relay connect during restart, worker restart after kill -9) with committed budgets and an A/A noise floor. | `scripts/bench/rss_bench_v2.py`, `scripts/bench/hooks-load.py`, `scripts/e2e/harness.py`, `.github/workflows/check.yml` |
| P1 | S | now | Make `KillProcessTree` follow the eval ladder (SIGTERM to the group, poll, then SIGKILL) with pid plus start time identity. | `api-go/internal/rustcore/kill_unix.go`, `api-go/internal/rustcore/children.go`, `api-go/cmd/xmustard-eval/proc.go` |
| P1 | M | workers | Record an ownership file per spawned worker under the data directory and kill only identity-matching survivors of a dead owner at startup. | `api-go/internal/shims/shims.go`, `api-go/cmd/xmustard-api/api_lock_unix.go`, `api-go/cmd/xmustard-eval/proc.go` |
| P1 | S | workers | Add a version-policy data file per worker (supported, graceful, unsupported, broken ranges), rate at the cheapest reliable signal, and bound the `--version` probe with a timeout and a limited reader. | `api-go/cmd/xmustard-eval/drivers.go`, `api-go/cmd/xmustard-eval/runner.go` |
| P1 | S | workers | Give each driver a protocol-level `interruptTurn` that waits for the terminal event under a deadline and retires the process only after it; wait for the turn-started signal before cancelling. | `api-go/cmd/xmustard-eval/proc.go`, `api-go/internal/rustcore/worker.go` |
| P1 | M | workers | Add the approval and user-input event kinds, a `respond` method that validates the pending id, and one pure disposition function that never auto-approves an unresolved path; persist an ask under the human-approver role. | `api-go/internal/mcpserver/elicitation.go`, `api-go/internal/safepath/safepath.go`, `api-go/internal/workspaceops/human_approval.go` |
| P1 | M | workers | Persist a worker-turn record and reconcile it at startup: rewind unaccepted runs, resend unattended prompts at most three times, hold user prompts as queued, expire pending approvals. | `api-go/internal/workspaceops/session_ledger.go`, `api-go/internal/govstore/sessions.go` |
| P1 | L | eval | Add a transcript replay format and an in-memory transport that asserts every outbound frame, with labelled gates for ordering-sensitive cases. | `api-go/cmd/xmustard-eval/drivers_test.go`, `api-go/internal/conformance/suite.go`, `integrations/pi/test/fixtures/scripted-provider.ts` |
| P1 | M | eval | Add a scripted fake-agent format (emit, sleep, detach, exit, kill MCP server, oversized result) with expected outcomes per scenario. | `api-go/cmd/xmustard-eval/fakeagent.go`, `api-go/cmd/xmustard-eval/main_test.go` |
| P1 | S | eval | Switch `scrubbedEnv` to a per-driver allowlist that deletes the host-session `CLAUDE_*` variables and `ELECTRON_RUN_AS_NODE`; record the variable names in the run manifest. | `api-go/cmd/xmustard-eval/corpus.go`, `api-go/cmd/xmustard-eval/drivers.go` |
| P1 | S | eval | Bound the version and MCP-server helper calls with a context timeout and a limited reader; refuse eval runs when the core is a cargo fallback. | `api-go/cmd/xmustard-eval/drivers.go`, `api-go/internal/rustcore/root.go` |
| P1 | S | now | Return a typed worker error (spawn, exited before init, exited, protocol, wedged) with the exit code and a bounded stderr first line. | `api-go/internal/rustcore/worker.go` |
| P1 | S | now | Set an explicit scanner buffer in the two activity readers that use the default 64 KiB limit. | `api-go/internal/workspaceops/context_replays.go`, `api-go/internal/workspaceops/workspace_reads.go` |
| P1 | S | now | Route the three direct `git` calls through `gitdiff.Command` and add `safe.bareRepository=explicit` and `maintenance.auto=false` to the pins. | `api-go/internal/workspaceops/context_packet.go`, `api-go/internal/workspaceops/workspace_reads.go`, `api-go/internal/gitdiff/gitdiff.go` |
| P1 | S | now | Implement the data-directory lock on non-Unix platforms with `LockFileEx` and add a build-tagged test. | `api-go/cmd/xmustard-api/api_lock_other.go`, `api-go/cmd/xmustard-api/procstart_other.go` |
| P1 | S | now | Validate the bearer token and session id as printable ASCII without CR or LF before the relay writes a header; cap concurrent request threads at the shim's 8. | `rust-core/src/bin/xmustard-relay.rs`, `api-go/cmd/xmustard-mcp/main.go` |
| P1 | S | CLI | Treat 503 with `Retry-After` as retryable inside the relay's restart grace. | `rust-core/src/bin/xmustard-relay.rs`, `api-go/cmd/xmustard-mcp/main.go` |
| P1 | S | CLI | Add a comment heartbeat to the SSE response during a call and liveness fields to health (in-flight, overload refusals, restart generation). | `api-go/internal/mcpserver/streamable.go`, `api-go/cmd/xmustard-api/main.go` |
| P1 | S | CLI, eval | Add a closed failure enum and a hop field to the tool-result and JSON-RPC error data. | `rust-core/src/bin/xmustard-relay.rs`, `integrations/pi/src/http.ts`, `api-go/internal/mcpserver/backend.go` |
| P1 | M | CLI | Publish `xmustard_protocol` and a capability map from `/api/health` and the initialize result; generate the Pi tool table from the Go table. | `api-go/internal/mcpserver/streamable.go`, `api-go/internal/mcpserver/server.go`, `integrations/pi/src/tools.ts` |
| P1 | M | release | Before restarting on a new binary, take a `VACUUM INTO` backup, refuse when the binary's schema version is lower than the file's, and start the new binary as a trial that reports ready after migration and check. | `api-go/internal/daemon/install.go`, `api-go/cmd/xmustard-ops/setup.go`, `api-go/internal/govstore/backup.go`, `api-go/internal/govstore/migrate.go` |
| P1 | S | release | Have `ops setup` write `XMUSTARD_CORE_BIN` into the unit environment. | `api-go/internal/daemon/spec.go`, `api-go/cmd/xmustard-ops/setup.go` |
| P1 | M | release, now | Log a startup phase table behind `XMUSTARD_STARTUP_PROFILE=1` and always log time to listen, store ready and first index stamp. | `api-go/cmd/xmustard-api/main.go`, `api-go/cmd/xmustard-api/daemon_lifecycle.go` |
| P1 | M | eval | Add a terminal `Check` job, make a head-over-base memory regression blocking, and fail the base step when no valid repeat exists. | `.github/workflows/check.yml`, `scripts/bench/rss_bench_v2.py` |
| P1 | S | now | Wire the e2e scripts and `hooks-load.py` into `make e2e` and a CI job. | `Makefile`, `scripts/e2e/harness.py`, `.github/workflows/check.yml` |
| P1 | M | now | Add `testing.F` targets for the untrusted-input parsers and a Rust never-panics corpus test. | `api-go/internal/mcpserver`, `api-go/internal/redact`, `api-go/internal/gitdiff`, `api-go/internal/anchor`, `rust-core/src/bin/xmustard-relay.rs`, `rust-core/src/gitindex/reader.rs` |
| P1 | M | now, eval | Add `make edge` with tiered cases, JSON reports per tier and PASS, FAIL, TIMEOUT and SKIPPED statuses; add `make edge-prove` for base-versus-head proof. | `Makefile`, `scripts/e2e/harness.py`, `eval/tasks/README.md` |
| P1 | S | now | Replace elapsed-time assertions with counter or event assertions; add a nightly `-race -count=3` run and a skip-reason convention. | `api-go/cmd/xmustard-api/hooks_routes_test.go`, `rust-core/src/bin/xmustard-relay.rs`, `AGENTS.md` |
| P1 | S | CLI | Commit measured context bytes per surface and fail growth over the merge parent without a label. | `api-go/internal/mcpserver/descriptions_test.go`, `api-go/internal/mcpserver/tools_list_budget_test.go`, `.github/workflows/check.yml` |
| P1 | S | release | Add a macOS CI job. | `.github/workflows/check.yml` |
| P1 | M | workers | Give each worker run its own detached worktree under a managed directory; adopt the managed-path shape check and Git's own removal refusals. | `api-go/cmd/xmustard-eval/worktree.go`, `api-go/internal/workspaceops/register_roots.go` |
| P1 | M | workers | Store project-supplied commands only with a human approval of a digest of their text, re-checked before each run. | `api-go/cmd/xmustard-api/route_gates.go`, `api-go/internal/workspaceops/outcome_commands.go` |
| P1 | M | workers | Add a run-scoped secret request with a one-use HMAC handle, a 0700 store at 0600, a 24 h TTL and read-then-delete consumption. | `api-go/internal/workspaceops/run_control.go`, `api-go/internal/redact/redact.go` |
| P1 | S | workers, CLI | Add a credit window to the new event stream so a slow consumer pauses the producer. | `api-go/internal/mcpserver/streamable.go`, `api-go/cmd/xmustard-api/hooks_routes.go` |
| P2 | S | now | Run one transaction per migration and publish progress into the store health block. | `api-go/internal/govstore/migrate.go`, `api-go/internal/govstore/store.go` |
| P2 | M | now | Add uptime, a low-frequency tree RSS sample, spawn and handshake latency and per-root index state to the full health view. | `api-go/cmd/xmustard-api/health_budget.go`, `api-go/internal/budget/governor.go`, `api-go/internal/mcpserver/usage.go` |
| P2 | M | workers | Register each worker as a budgeted child with an idle timer and report it through diagnostics. | `api-go/internal/budget/budget.go`, `api-go/internal/rustcore/worker_governor.go` |
| P2 | M | workers | Make the unit of worker configuration a named instance with a private config and home directory; strip ambient credentials and treat an empty secret as unreadable. | `api-go/cmd/xmustard-eval/drivers.go`, `api-go/internal/workspaceops/openai_providers.go` |
| P2 | M | now | Spool record-only hook events when the API is unreachable, with a per-session dedupe key. | `api-go/cmd/xmustard-hook/main.go`, `rust-core/src/bin/xmustard-cursor.rs`, `api-go/cmd/xmustard-api/hooks_routes.go` |
| P2 | S | workers | Make the hook budget per client and event and record per-event timeout counts. | `api-go/cmd/xmustard-api/hooks_routes.go`, `api-go/internal/hooks/claude.go` |
| P2 | M | now | Extend the shim inventory to `xmustard-relay` and `xmustard-cursor`. | `api-go/internal/shims/shims.go`, `api-go/cmd/xmustard-mcp/main.go` |
| P2 | M | workers | Allow a provider credential slot to hold a reference to an external secret provider; drop the stored key when `base_url` changes. | `api-go/internal/workspaceops/openai_providers.go` |
| P2 | L | CLI | Add one-time pairing that narrows and short-lived tickets for streaming connections. | `api-go/cmd/xmustard-api/main.go`, `api-go/cmd/xmustard-api/security_middleware.go` |
| P2 | M | CLI | Add a subscription endpoint with snapshot, delta or `replay_after` as the first message kind. | `api-go/internal/mcpserver/backend.go`, `api-go/cmd/xmustard-api/mcp_routes.go`, `api-go/internal/workspaceops/terminal.go` |
| P2 | M | release | Add a wire-size benchmark with per-scenario ceilings to the bench-test target. | `scripts/bench/rss_bench_v2.py`, `api-go/internal/mcpserver/streamable_test.go`, `Makefile` |
| P2 | S | release | Add a preface to `docs/SECURITY.md` with the model, principals, boundaries, intended behaviours and a triage rule. | `docs/SECURITY.md` |
| P2 | L | eval | Add a model-in-the-loop tool-use suite with bad, guard and control cases, graded by unit-tested Go. | `api-go/internal/mcpserver/tools.go`, `eval/tasks/memory_lifecycle/injection_safety.json` |
| P2 | L | CLI | Decide whether Windows is in scope for the harness; if so, gate on a Windows CI job before the CLI ships. | `api-go/internal/rustcore/kill_windows.go` |

## 6. Not checked

- Whether `api.owner` is read for liveness by `daemon status`, and whether a stale record after a crash misleads it.
- Whether the daemon Spec exports a core path (`api-go/internal/daemon/spec.go` was not opened).
- How `api-go/internal/govstore/retention.go` schedules its work, and whether a restart loop rescans.
- The Go stdio shim's behaviour on a 503 and on a restart mid-request, beyond the in-flight map and the posture-lookup timeout.
- Whether the React frontend caches API responses across a reconnect.
- Whether a build tag excludes `api-go/cmd/xmustard-eval/proc.go` on non-Unix platforms.
- Whether launchd's `ThrottleInterval` bounds a crash-looping API in practice.
- Whether `load_avg` in the budget provenance invalidates a run.
- The rule in `api-go/internal/mcpserver/tools_list_budget_test.go`.
- Whether changing a provider's `base_url` drops its stored key variable.
- How integration credentials stored through `POST .../integrations` are kept.
- Whether revocation races with an in-flight request.
- Whether the Rust relay exits when its client dies without closing stdin.
- Whether session import tolerates a rewritten or partially written transcript file, or a FIFO where a file is expected.
- Whether tool output clipping in `api-go/internal/toolbudget/toolbudget.go` is UTF-8 safe.
- Whether the xMustard-ops CLI takes a write lock on a read-only call.
- Whether Go's `os.RemoveAll` follows Windows junctions.
- The minimum Git version xMustard documents.
- The retry policy of the eval runner for transient client failures.
- The contents of `api-go/internal/workspaceops/run_state_machine_test.go`.
- Whether the fixture-capture command discards the sanitizer's error.
- Whether unusual characters in test output disturb the CI runner.
- The contents of the Pi pinned-mirror test and the Claude Code and Codex hook files.
- The two ignored Rust tests' behaviour when run alone.
- That the nine date-pinned tests still fail: the grounding map records the failures at f7d495dd and they were not rerun.
- SSH details for the Linux build box.
- For the commit-log-only items (lazy CLI startup, session release on idle, workflow-run resumption): the source files behind the commits were not opened.
- Symlink-specific copy hardening in t3's fixture workspaces.