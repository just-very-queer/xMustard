package workspaceops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"xmustard/api-go/internal/lazyre"
	"xmustard/api-go/internal/rustcore"
)

var activeRunProcesses sync.Map
var cancelledRunIDs sync.Map

// maxRunOutputBytes caps the in-RAM tail of a managed run's combined output (the
// full stream still goes to the run's .log file on disk).
const maxRunOutputBytes = 1 << 20 // 1 MiB

// boundedTail is an io.Writer that retains only the last `max` bytes written while
// counting the total, so capturing a run's output can't grow the heap unbounded.
type boundedTail struct {
	buf       []byte
	max       int
	total     int64
	truncated bool
}

func (b *boundedTail) Write(p []byte) (int, error) {
	b.total += int64(len(p))
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		b.truncated = true
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.max {
		b.buf = b.buf[len(b.buf)+len(p)-b.max:]
		b.truncated = true
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *boundedTail) String() string { return string(b.buf) }

var defaultCodexModels = []string{
	"gpt-5.4",
	"gpt-5.4-mini",
	"gpt-5.3-codex",
	"gpt-5.3-codex-spark",
	"gpt-5.2-codex",
}

var opencodeModelTokenPattern = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:-]*(/[A-Za-z0-9][A-Za-z0-9._:-]*)+$`)

var runManagedCommand = rustcore.RunManagedCommand
var planningCommandTimeout = 60 * time.Second
var planningRustCoreBuffer = 5 * time.Second

type appSettings struct {
	LocalAgentType string  `json:"local_agent_type"`
	CodexBin       *string `json:"codex_bin"`
	OpencodeBin    *string `json:"opencode_bin"`
	CodexArgs      *string `json:"codex_args"`
	CodexModel     *string `json:"codex_model"`
	OpencodeModel  *string `json:"opencode_model"`
	PostgresDSN    *string `json:"postgres_dsn"`
	PostgresSchema string  `json:"postgres_schema"`
	// Context-governance: whether shared-context entries must be verified by
	// multiple agents before promotion, and how many distinct approvals are needed.
	RequireMultiAgentVerification *bool `json:"require_multi_agent_verification,omitempty"`
	ContextVerificationThreshold  int   `json:"context_verification_threshold,omitempty"`
	// PrincipalDistinctness is the verifier distinctness policy (D-16): "token" (the
	// default) or "owner".
	PrincipalDistinctness string `json:"principal_distinctness,omitempty"`
	// TrustedRunKeyPrincipals lists the principals that may ASSERT a run or session
	// scope key (WS-29b). A run key is caller-supplied, so which principals may name one
	// is an operator SETTING rather than a hard-coded rule (owner decision
	// 2026-10-03): an unlisted principal is refused and the refusal is audited. Unset
	// trusts nobody, so the default fails closed.
	TrustedRunKeyPrincipals []string `json:"trusted_run_key_principals,omitempty"`
	// RecallEchoDiscount turns on the echo-proof recall discount (WS-N7). Unset, nil or
	// false keeps today's ranking: the discount is opt-in until the offline retrieval
	// gate proves it does not regress (owner decision OQ-N7).
	RecallEchoDiscount *bool `json:"recall_echo_discount,omitempty"`
}

// AuditRunKeyRefused is the audit action recorded when a principal the operator did not
// list asserts a run or session scope key.
const AuditRunKeyRefused = "run_key_refused"

// trustsRunKey reports whether principal may assert a run or session scope key. The
// comparison is the same case-insensitive principal identity the store uses, so a
// setting naming "Alice" matches the principal "alice".
func trustsRunKey(settings *appSettings, principal string) bool {
	for _, p := range settings.TrustedRunKeyPrincipals {
		if strings.EqualFold(strings.TrimSpace(p), strings.TrimSpace(principal)) {
			return true
		}
	}
	return false
}

// cleanRunKeyPrincipals trims, lower-cases and de-duplicates the operator's list, so a
// setting naming the same principal twice does not read as two entries and a stray
// spacing does not make the list fail to match.
func cleanRunKeyPrincipals(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

type PlanApproveRequest struct {
	Feedback *string `json:"feedback"`
}

type PlanRejectRequest struct {
	Reason string `json:"reason"`
}

// runStatusCompleted is the canonical successful terminal status. The managed-run
// finalize writes it, and a provider-backed run finishes with it too, so every reader
// that decides whether a run is finished (cancel, retry, review, the review-ready
// scan) agrees on one success value.
const runStatusCompleted = "completed"

// runStatusSucceededLegacy is the status provider runs persisted before they shared
// runStatusCompleted. Records already on disk still carry it, so a run read maps it
// onto runStatusCompleted (normalizeRunStatus), and a status that arrives without
// passing through a run read is still recognised as terminal.
const runStatusSucceededLegacy = "succeeded"

// normalizeRunStatus maps a stored legacy successful status onto the canonical one, so
// a provider run recorded before the fix reads as finished work everywhere a run record
// is loaded (and is never reported as still running).
func normalizeRunStatus(status string) string {
	if strings.EqualFold(strings.TrimSpace(status), runStatusSucceededLegacy) {
		return runStatusCompleted
	}
	return status
}

// isTerminalRunStatus reports end states a run cannot transition out of.
func isTerminalRunStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "cancelled", runStatusCompleted, runStatusSucceededLegacy, "failed", "error", "interrupted":
		return true
	}
	return false
}

// managedRun is the in-memory handle for a live run: the supervised process plus the
// workspace it belongs to, so a workload-aware shutdown can persist its interrupted
// state (which needs the workspace id) before reaping it.
type managedRun struct {
	cmd         *exec.Cmd
	workspaceID string
}

func CancelRun(dataDir string, workspaceID string, runID string) (*runRecord, error) {
	// The cancel transition runs through the serialized run transaction so it can't
	// interleave with the launch/running/finalize writes. fn loads the authoritative
	// status under the run lock: a run already terminal is an idempotent no-op (and is
	// NEVER signalled — its persisted PID may have been reused by an unrelated host
	// process group since it completed, XM-NEW-006 host-safety).
	cancelled := false
	run, err := mutateRun(dataDir, workspaceID, runID, func(r *runRecord) (bool, error) {
		if isTerminalRunStatus(r.Status) {
			return false, nil
		}
		completedAt := nowUTC()
		exitCode := -15
		r.Status = "cancelled"
		r.CompletedAt = &completedAt
		r.PID = nil // clear the PID so nothing can signal it after reap
		if r.ExitCode == nil {
			r.ExitCode = &exitCode
		}
		cancelled = true
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if !cancelled {
		return run, nil // already terminal — idempotent
	}
	// Cancelled status is now durably persisted (the authoritative signal a concurrent
	// finalize will read under the same lock). Mark + signal the LIVE supervised handle
	// only — never a bare persisted PID.
	_, active := activeRunProcesses.Load(runID)
	cancelledRunIDs.Store(runID, struct{}{})
	if processValue, ok := activeRunProcesses.Load(runID); ok {
		if mp, ok := processValue.(*managedRun); ok && mp.cmd != nil && mp.cmd.Process != nil {
			terminateManagedRunCommand(mp.cmd)
		}
	}
	// A run that was never active is not reaped by runManagedProcess; the durable
	// cancelled status is authoritative, so drop the in-memory marker to keep
	// cancelledRunIDs from accumulating.
	if !active {
		cancelledRunIDs.Delete(runID)
	}
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		run.IssueID,
		runID,
		"run.cancelled",
		"Cancelled run "+runID,
		operatorActor(),
		map[string]any{"runtime": run.Runtime, "model": run.Model},
	); err != nil {
		return nil, err
	}
	return run, nil
}

func RetryRun(dataDir string, workspaceID string, runID string) (*runRecord, error) {
	// The retry's new record is created under the origin run's transaction lock and
	// carries the origin's run id in RetryOf, so two concurrent retries cannot both
	// pass the terminal-state check and both start a worker against the same worktree:
	// each looks, while holding the lock, for a retry of this origin that is still in
	// flight (queued, planning or running), and the second caller finds the first's
	// record and refuses. RetryOf is lineage only: a retry that has itself finished,
	// failed or been cancelled does not block the next one, so a run can be retried
	// again over time, as it could before. The origin itself is never rewritten, and a
	// crash after the new record is saved leaves a queued retry that must be cancelled
	// before the origin can be retried again — nothing else has to be put back.
	var retried runRecord
	var providerRetry *providerRetryStart
	rootPath := ""
	_, err := mutateRun(dataDir, workspaceID, runID, func(current *runRecord) (bool, error) {
		// Only retry a run that has reached a terminal state. Retrying a queued/
		// planning/running run would start a second worker against the same worktree,
		// spend tokens twice, and race on files/verification records (XM-NEW-007).
		if !isTerminalRunStatus(current.Status) {
			return false, fmt.Errorf("cannot retry a run in status %q; cancel it first", current.Status)
		}
		if live, err := liveRetryOf(dataDir, workspaceID, runID); err != nil {
			return false, err
		} else if live != nil {
			return false, Conflict(fmt.Sprintf("run %s already has a retry in flight (%s, status %s)", runID, live.RunID, live.Status))
		}
		snapshot, err := loadSnapshot(dataDir, workspaceID)
		if err != nil {
			return false, err
		}
		rootPath = snapshot.Workspace.RootPath
		// A provider-backed run re-executes through the provider path: its runtime is
		// not a CLI one, so buildRuntimeCommand would refuse it. Its queued record is
		// saved here, under the origin's lock and with RetryOf set, like a CLI retry's,
		// so a concurrent retry finds it; the model call runs after the lock is released.
		if provider, ok := isProviderRuntime(current.Runtime); ok {
			rec, chosenProvider, chosenModel, err := newProviderRetry(dataDir, workspaceID, current, provider)
			if err != nil {
				return false, err
			}
			retried = rec
			providerRetry = &providerRetryStart{origin: *current, provider: chosenProvider, model: chosenModel}
			return false, nil
		}
		if err := validateRuntimeModel(dataDir, current.Runtime, current.Model); err != nil {
			return false, err
		}
		command, err := buildRuntimeCommand(dataDir, current.Runtime, current.Model, snapshot.Workspace.RootPath, current.Prompt)
		if err != nil {
			return false, err
		}
		newRunID := "run_" + hashID(workspaceID, current.IssueID, nowUTC())[:12]
		worktree := current.Worktree
		if worktree == nil {
			worktree = readWorktreeStatus(snapshot.Workspace.RootPath)
		}
		originRunID := current.RunID
		retried = runRecord{
			RunID:          newRunID,
			WorkspaceID:    workspaceID,
			IssueID:        current.IssueID,
			Runtime:        current.Runtime,
			Model:          current.Model,
			Status:         "queued",
			Title:          fmt.Sprintf("%s:%s", current.Runtime, current.IssueID),
			Prompt:         current.Prompt,
			Command:        command,
			CommandPreview: shellPreview(command),
			LogPath:        filepath.Join(dataDir, "workspaces", workspaceID, "runs", newRunID+".log"),
			OutputPath:     filepath.Join(dataDir, "workspaces", workspaceID, "runs", newRunID+".out.json"),
			CreatedAt:      nowUTC(),
			RunbookID:      current.RunbookID,
			Worktree:       worktree,
			GuidancePaths:  append([]string{}, current.GuidancePaths...),
			RetryOf:        &originRunID,
		}
		// Save the retried record inside the origin's lock, so the origin cannot be
		// retried a second time before this record is visible to liveRetryOf.
		if err := saveRunRecord(dataDir, retried); err != nil {
			return false, err
		}
		return false, nil // the origin itself does not change; only the new record is written
	})
	if err != nil {
		return nil, err
	}
	if providerRetry != nil {
		startProviderRetry(dataDir, providerRetry.origin, &retried, providerRetry.provider, providerRetry.model)
		return &retried, nil
	}
	startManagedRun(dataDir, retried, rootPath)
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		retried.IssueID,
		retried.RunID,
		"run.retried",
		fmt.Sprintf("Retried %s run for %s", retried.Runtime, retried.IssueID),
		activityActor{
			Kind:    "agent",
			Name:    retried.Runtime,
			Runtime: ptr(retried.Runtime),
			Model:   ptr(retried.Model),
			Key:     "agent:" + retried.Runtime + ":" + retried.Model,
			Label:   retried.Runtime + ":" + retried.Model,
		},
		map[string]any{"previous_run_id": runID, "runtime": retried.Runtime, "model": retried.Model},
	); err != nil {
		return nil, err
	}
	return &retried, nil
}

// liveRetryOf returns the retry of originID that is still in flight (queued, planning
// or running), or nil. A retry's record carries the origin's run id in RetryOf, as
// lineage; a retry that has reached a terminal state is not in flight and does not
// block a later retry of the same origin.
func liveRetryOf(dataDir, workspaceID, originID string) (*runRecord, error) {
	runs, err := listRuns(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	for idx := range runs {
		if runs[idx].RetryOf != nil && *runs[idx].RetryOf == originID && !isTerminalRunStatus(runs[idx].Status) {
			return &runs[idx], nil
		}
	}
	return nil, nil
}

// planAgentCall is the agent call GenerateRunPlan makes. It is a var so a test can
// interleave a state change (a cancel) with the call and prove the plan is not
// written back over it.
var planAgentCall = callAgentForPlan

func GenerateRunPlan(dataDir string, workspaceID string, runID string) (*RunPlan, error) {
	// Plan generation calls an agent and can take a while; the status it reads must be
	// the status it writes back. Decide under the run lock that the run is still
	// plannable, then release it for the call, then re-check under the lock before
	// writing the plan, so a cancel or launch that lands during the call is not
	// clobbered back to "planning".
	run, err := mutateRun(dataDir, workspaceID, runID, func(current *runRecord) (bool, error) {
		if current.Status != "queued" && current.Status != "planning" {
			return false, Conflict(fmt.Sprintf("cannot generate plan for run in status %s", current.Status))
		}
		return false, nil // decision only; the write happens after the agent call
	})
	if err != nil {
		return nil, err
	}
	runbookID := firstNonEmptyPtr(run.RunbookID)
	packet, err := BuildIssueWorkPacket(dataDir, workspaceID, run.IssueID, runbookID)
	if err != nil {
		return nil, err
	}
	result, err := planAgentCall(dataDir, run.Runtime, run.Model, packet.Workspace.RootPath, buildPlanningPrompt(packet))
	if err != nil {
		return nil, err
	}
	plan := &RunPlan{
		PlanID:    "plan_" + hashID(workspaceID, runID, nowUTC())[:12],
		RunID:     runID,
		Phase:     "awaiting_approval",
		Steps:     result.Steps,
		Summary:   result.Summary,
		Reasoning: result.Reasoning,
		CreatedAt: nowUTC(),
	}
	run, err = mutateRun(dataDir, workspaceID, runID, func(current *runRecord) (bool, error) {
		if current.Status != "queued" && current.Status != "planning" {
			return false, Conflict(fmt.Sprintf("run left the plannable state during plan generation (status %s); the plan was not saved", current.Status))
		}
		current.Status = "planning"
		current.Plan = plan
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		run.IssueID,
		runID,
		"run.plan_generated",
		"Generated plan for "+run.IssueID,
		activityActor{
			Kind:    "agent",
			Name:    run.Runtime,
			Runtime: ptr(run.Runtime),
			Model:   ptr(run.Model),
			Key:     "agent:" + run.Runtime + ":" + run.Model,
			Label:   run.Runtime + ":" + run.Model,
		},
		map[string]any{"plan_id": plan.PlanID, "step_count": len(plan.Steps)},
	); err != nil {
		return nil, err
	}
	return plan, nil
}

func GetRunPlan(dataDir string, workspaceID string, runID string) (*RunPlan, error) {
	run, err := ReadRun(dataDir, workspaceID, runID)
	if err != nil {
		return nil, err
	}
	if run.Plan == nil {
		return nil, NotFoundErr(fmt.Sprintf("no plan found for run %s", runID))
	}
	return run.Plan, nil
}

// runRecordPath is the single on-disk location of a run's JSON record.
func runRecordPath(dataDir, workspaceID, runID string) string {
	return filepath.Join(dataDir, "workspaces", workspaceID, "runs", runID+".json")
}

// runLockKey is the path-keyed transaction-lock key for a single run's record, so
// every state transition of the same run serializes through lockStore.
func runLockKey(dataDir, workspaceID, runID string) string {
	return runRecordPath(dataDir, workspaceID, runID)
}

// mutateRun is the ONE serialized transaction for every run state change — approve,
// launch→running, finalization, failure, cancel, reject. It holds the per-run store
// lock, loads the authoritative record ONCE, lets fn validate the transition and mutate
// it in place, then commits via saveRunRecord (which bumps MirrorRevision exactly once,
// atomically writes JSON — the source of truth — and mirrors that immutable snapshot to
// Postgres). Holding the lock across load→validate→write closes the cancel-vs-finalize
// and start-vs-cancel races: no two actors can interleave a read-modify-write on the
// same run, so the JSON status is single-valued and every persisted revision is unique +
// strictly monotonic — which is exactly what the PG mirror's "skip seq <= stored" guard
// needs to never drop a state change (JSON and the mirror converge). fn returns
// (commit, error): commit=false is an idempotent no-op (e.g. the run is already
// terminal); a non-nil error aborts the transaction without writing. The *runRecord is
// a private copy loaded under the lock — fn mutates it, not shared state.
func mutateRun(dataDir, workspaceID, runID string, fn func(*runRecord) (bool, error)) (*runRecord, error) {
	unlock, err := lockStore(runLockKey(dataDir, workspaceID, runID))
	if err != nil {
		return nil, err
	}
	defer unlock()
	run, err := loadRun(dataDir, workspaceID, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, os.ErrNotExist
	}
	commit, err := fn(run)
	if err != nil {
		return nil, err
	}
	if !commit {
		return run, nil
	}
	if err := saveRunRecord(dataDir, *run); err != nil {
		return nil, err
	}
	// return the persisted snapshot carrying the just-bumped MirrorRevision.
	if persisted, lerr := loadRun(dataDir, workspaceID, runID); lerr == nil && persisted != nil {
		return persisted, nil
	}
	return run, nil
}

func ApproveRunPlan(dataDir string, workspaceID string, runID string, request PlanApproveRequest) (*RunPlan, error) {
	// The whole read-check-transition serializes through the run transaction so two
	// concurrent approvals can't both pass the awaiting_approval check and both start a
	// worker against the same worktree (only one process handle is then cancellable).
	// The loser, once it holds the lock, re-reads phase=approved and bails (XM-PRO-002).
	snapshot, err := loadSnapshot(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	feedback := trimOptional(request.Feedback)
	run, err := mutateRun(dataDir, workspaceID, runID, func(r *runRecord) (bool, error) {
		if r.Plan == nil {
			return false, os.ErrNotExist
		}
		if r.Plan.Phase != "awaiting_approval" && r.Plan.Phase != "modified" {
			return false, Conflict(fmt.Sprintf("plan is not awaiting approval (phase: %s)", r.Plan.Phase))
		}
		approvedAt := nowUTC()
		approver := "operator"
		modifiedSummary := (*string)(nil)
		if feedback != nil && r.Plan.Phase == "modified" {
			modifiedSummary = feedback
		}
		r.Plan.Phase = "approved"
		r.Plan.ApprovedAt = &approvedAt
		r.Plan.Approver = &approver
		r.Plan.Feedback = feedback
		r.Plan.ModifiedSummary = modifiedSummary
		r.Status = "queued"
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	startManagedRun(dataDir, *run, snapshot.Workspace.RootPath)
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		run.IssueID,
		runID,
		"run.plan_approved",
		"Approved plan for "+run.IssueID,
		operatorActor(),
		map[string]any{"feedback": feedback},
	); err != nil {
		return nil, err
	}
	return run.Plan, nil
}

func RejectRunPlan(dataDir string, workspaceID string, runID string, request PlanRejectRequest) (*RunPlan, error) {
	reason := strings.TrimSpace(request.Reason)
	run, err := mutateRun(dataDir, workspaceID, runID, func(r *runRecord) (bool, error) {
		if r.Plan == nil {
			return false, os.ErrNotExist
		}
		if isTerminalRunStatus(r.Status) {
			return false, nil // already cancelled/done — don't clobber a terminal run
		}
		r.Plan.Phase = "rejected"
		if reason != "" {
			r.Plan.Feedback = &reason
		}
		r.Status = "cancelled"
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		run.IssueID,
		runID,
		"run.plan_rejected",
		fmt.Sprintf("Rejected plan for %s: %s", run.IssueID, reason),
		operatorActor(),
		map[string]any{"reason": reason},
	); err != nil {
		return nil, err
	}
	return run.Plan, nil
}

func startManagedRun(dataDir string, run runRecord, workspaceRoot string) {
	go runManagedProcess(dataDir, run, workspaceRoot)
}

func runManagedProcess(dataDir string, run runRecord, workspaceRoot string) {
	persisted, err := loadRun(dataDir, run.WorkspaceID, run.RunID)
	if err != nil || persisted == nil {
		return
	}
	if persisted.Status == "planning" || persisted.Status == "cancelled" {
		return
	}

	if err := os.MkdirAll(filepath.Dir(run.LogPath), 0o755); err != nil {
		saveRunFailure(dataDir, run, err)
		return
	}
	logHandle, err := os.Create(run.LogPath)
	if err != nil {
		saveRunFailure(dataDir, run, err)
		return
	}
	defer logHandle.Close()

	command := exec.Command(run.Command[0], run.Command[1:]...)
	command.Dir = workspaceRoot
	command.Stdin = nil
	configureManagedRunCommand(command)
	// The full stream is persisted to the .log file on disk (logHandle); the in-RAM
	// capture used for the output snapshot + summary is a bounded tail, so a chatty
	// long-running agent can't grow the API's heap without limit (XM-POST-005).
	output := &boundedTail{max: maxRunOutputBytes}
	multi := io.MultiWriter(logHandle, output)
	command.Stdout = multi
	command.Stderr = multi
	if err := command.Start(); err != nil {
		saveRunFailure(dataDir, run, err)
		return
	}
	// Publish the live handle BEFORE claiming running, so a concurrent CancelRun can
	// signal the real process (never a reused PID) the moment it commits cancelled.
	activeRunProcesses.Store(run.RunID, &managedRun{cmd: command, workspaceID: run.WorkspaceID})
	startedAt := nowUTC()
	pid := command.Process.Pid
	// Claim the running transition under the run lock. If a cancel/reject already
	// committed a terminal status (start-vs-cancel race), DON'T overwrite it: kill the
	// process we just started, reap it, and leave the terminal record authoritative.
	claimed, cerr := mutateRun(dataDir, run.WorkspaceID, run.RunID, func(r *runRecord) (bool, error) {
		if isTerminalRunStatus(r.Status) {
			return false, nil
		}
		r.Status = "running"
		r.StartedAt = &startedAt
		r.PID = &pid
		return true, nil
	})
	if cerr != nil || claimed == nil || claimed.Status != "running" {
		terminateManagedRunCommand(command)
		_ = command.Wait()
		activeRunProcesses.Delete(run.RunID)
		cancelledRunIDs.Delete(run.RunID)
		return
	}

	waitErr := command.Wait()
	combinedOutput := output.String()
	_ = os.WriteFile(run.OutputPath, []byte(combinedOutput), 0o644)
	summary := summarizeRunOutput(run.Runtime, combinedOutput)
	// surface the true byte count + whether the in-RAM snapshot was truncated (the
	// full stream remains in the .log file).
	summary["output_bytes"] = output.total
	summary["output_truncated"] = output.truncated
	completedAt := nowUTC()
	exitCode := 0
	if command.ProcessState != nil {
		exitCode = command.ProcessState.ExitCode()
	}
	// Finalize under the run lock so the terminal status is decided against the
	// AUTHORITATIVE record: if a cancel committed first (in JSON or the in-memory
	// marker), the run converges to cancelled (operator intent wins) instead of being
	// clobbered to completed. This is the cancel-vs-finalize guarantee.
	final, ferr := mutateRun(dataDir, run.WorkspaceID, run.RunID, func(r *runRecord) (bool, error) {
		finalStatus := "completed"
		if isTerminalRunStatus(r.Status) {
			// a cancel or a workload-aware shutdown already terminalized this run
			// (cancelled/interrupted) under the lock — honor it, don't clobber it.
			finalStatus = r.Status
		} else if _, cancelled := cancelledRunIDs.Load(run.RunID); cancelled {
			finalStatus = "cancelled"
		} else if waitErr != nil {
			finalStatus = "failed"
		}
		r.Status = finalStatus
		r.CompletedAt = &completedAt
		r.ExitCode = &exitCode
		r.PID = nil // reaped: clear the PID so a later cancel can't signal a reused PID
		r.Summary = summary
		if waitErr != nil && finalStatus == "failed" {
			errText := waitErr.Error()
			r.Error = &errText
		}
		return true, nil
	})
	if ferr != nil || final == nil {
		activeRunProcesses.Delete(run.RunID)
		cancelledRunIDs.Delete(run.RunID)
		return
	}
	metrics := calculateRunMetrics(*final, len(combinedOutput))
	_ = saveRunMetricsRecord(dataDir, metrics)
	action := "run.completed"
	if final.Status != "completed" {
		action = "run." + final.Status
	}
	_ = appendRunActivityWithActor(
		dataDir,
		run.WorkspaceID,
		run.IssueID,
		run.RunID,
		action,
		strings.ReplaceAll(action, ".", " ")+" for "+run.IssueID,
		activityActor{
			Kind:    "agent",
			Name:    run.Runtime,
			Runtime: ptr(run.Runtime),
			Model:   ptr(run.Model),
			Key:     "agent:" + run.Runtime + ":" + run.Model,
			Label:   run.Runtime + ":" + run.Model,
		},
		map[string]any{"status": final.Status, "exit_code": final.ExitCode, "runtime": final.Runtime, "model": final.Model},
	)
	activeRunProcesses.Delete(run.RunID)
	cancelledRunIDs.Delete(run.RunID)
}

func configureManagedRunCommand(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateManagedRunCommand(command *exec.Cmd) {
	if command == nil || command.Process == nil {
		return
	}
	if err := signalManagedRunPID(command.Process.Pid); err == nil || errors.Is(err, os.ErrProcessDone) {
		return
	}
	_ = command.Process.Signal(syscall.SIGTERM)
}

func signalManagedRunPID(pid int) error {
	if pid <= 0 {
		return os.ErrProcessDone
	}
	return syscall.Kill(-pid, syscall.SIGTERM)
}

func saveRunFailure(dataDir string, run runRecord, err error) {
	errText := err.Error()
	// Route the failure transition through the serialized run transaction; if a cancel
	// already committed a terminal status, honor it (don't clobber cancelled→failed).
	updated, mErr := mutateRun(dataDir, run.WorkspaceID, run.RunID, func(r *runRecord) (bool, error) {
		if isTerminalRunStatus(r.Status) {
			return false, nil
		}
		completedAt := nowUTC()
		r.Status = "failed"
		r.CompletedAt = &completedAt
		r.Error = &errText
		r.PID = nil
		r.Summary = map[string]any{"event_count": 0, "tool_event_count": 0, "text_excerpt": nil, "last_event_type": nil}
		return true, nil
	})
	failed := run
	if mErr == nil && updated != nil {
		failed = *updated
	} else {
		// the record may not exist yet (pre-create failure); fall back to a direct write.
		failed.Status = "failed"
		completedAt := nowUTC()
		failed.CompletedAt = &completedAt
		failed.Error = &errText
		failed.Summary = map[string]any{"event_count": 0, "tool_event_count": 0, "text_excerpt": nil, "last_event_type": nil}
		_ = saveRunRecord(dataDir, failed)
	}
	metrics := calculateRunMetrics(failed, 0)
	_ = saveRunMetricsRecord(dataDir, metrics)
	_ = os.WriteFile(run.LogPath, []byte(errText), 0o644)
	_ = appendRunActivityWithActor(
		dataDir,
		run.WorkspaceID,
		run.IssueID,
		run.RunID,
		"run.failed",
		"run failed for "+run.IssueID,
		activityActor{
			Kind:    "agent",
			Name:    run.Runtime,
			Runtime: ptr(run.Runtime),
			Model:   ptr(run.Model),
			Key:     "agent:" + run.Runtime + ":" + run.Model,
			Label:   run.Runtime + ":" + run.Model,
		},
		map[string]any{"status": failed.Status, "runtime": failed.Runtime, "model": failed.Model, "error": errText},
	)
}

func loadSettings(dataDir string) (*appSettings, error) {
	path := filepath.Join(dataDir, "settings.json")
	settings := &appSettings{LocalAgentType: "codex", PostgresSchema: "xmustard"}
	if err := readJSON(path, settings); err != nil {
		if os.IsNotExist(err) {
			return settings, nil
		}
		return nil, err
	}
	if strings.TrimSpace(settings.LocalAgentType) == "" {
		settings.LocalAgentType = "codex"
	}
	if strings.TrimSpace(settings.PostgresSchema) == "" {
		settings.PostgresSchema = "xmustard"
	}
	return settings, nil
}

func validateRuntimeModel(dataDir string, runtime string, model string) error {
	settings, err := loadSettings(dataDir)
	if err != nil {
		return err
	}
	switch runtime {
	case "codex":
		binary := resolveBinary(settings.CodexBin, "codex")
		if binary == "" {
			return Invalid(fmt.Sprintf("runtime %s is not available", runtime))
		}
		if !slices.Contains(defaultCodexModels, model) {
			return Invalid(fmt.Sprintf("model %s is not available for runtime %s", model, runtime))
		}
	case "opencode":
		binary := resolveBinary(settings.OpencodeBin, "opencode")
		if binary == "" {
			return Invalid(fmt.Sprintf("runtime %s is not available", runtime))
		}
		models := detectOpencodeModels(binary)
		if len(models) > 0 && !slices.Contains(models, model) {
			return Invalid(fmt.Sprintf("model %s is not available for runtime %s", model, runtime))
		}
	default:
		return Invalid(fmt.Sprintf("runtime %s is not available", runtime))
	}
	return nil
}

func buildRuntimeCommand(dataDir string, runtime string, model string, workspacePath string, prompt string) ([]string, error) {
	settings, err := loadSettings(dataDir)
	if err != nil {
		return nil, err
	}
	if runtime == "codex" {
		codexBin := resolveBinary(settings.CodexBin, "codex")
		if codexBin == "" {
			return nil, Invalid(fmt.Sprintf("runtime %s is not available", runtime))
		}
		args, err := sanitizeCodexArgs(firstNonEmptyPtr(settings.CodexArgs))
		if err != nil {
			return nil, err
		}
		return append([]string{
			codexBin,
			"exec",
			"--json",
			"--skip-git-repo-check",
			"-s",
			"workspace-write",
			"-C",
			workspacePath,
			"-m",
			model,
		}, append(args, prompt)...), nil
	}
	opencodeBin := resolveBinary(settings.OpencodeBin, "opencode")
	if opencodeBin == "" {
		return nil, Invalid(fmt.Sprintf("runtime %s is not available", runtime))
	}
	return []string{
		opencodeBin,
		"run",
		"--format",
		"json",
		"--dir",
		workspacePath,
		"-m",
		model,
		prompt,
	}, nil
}

func detectOpencodeModels(binary string) []string {
	// bounded: 15 s, 1 MiB of output, own process group killed with it, tracked for
	// shutdown. The CLI is an external agent runtime, so it runs only when asked for.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "models")
	command.WaitDelay = 2 * time.Second
	rustcore.IsolateProcessTree(command)
	out := &cappedBuffer{max: 1 << 20}
	command.Stdout = out
	if err := command.Start(); err != nil {
		return nil
	}
	untrack := rustcore.TrackChild(command)
	noteHelperSpawn()
	err := command.Wait()
	untrack()
	rustcore.KillProcessTree(command)
	if err != nil {
		return nil
	}
	return parseOpencodeModelsOutput(out.String())
}

func resolveBinary(configuredValue *string, defaultName string) string {
	candidate := firstNonEmptyPtr(configuredValue)
	if candidate != "" {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if resolved, err := exec.LookPath(candidate); err == nil {
			return resolved
		}
		return ""
	}
	resolved, err := exec.LookPath(defaultName)
	if err != nil {
		return ""
	}
	return resolved
}

func parseOpencodeModelsOutput(output string) []string {
	normalized := []string{}
	seen := map[string]struct{}{}
	push := func(candidate string) {
		token := strings.TrimSpace(strings.Trim(candidate, ","))
		if token == "" {
			return
		}
		if !opencodeModelTokenPattern.MatchString(token) {
			return
		}
		if _, exists := seen[token]; exists {
			return
		}
		seen[token] = struct{}{}
		normalized = append(normalized, token)
	}

	stripped := strings.TrimSpace(output)
	if stripped == "" {
		return []string{}
	}
	if strings.HasPrefix(stripped, "[") {
		var payload any
		if err := json.Unmarshal([]byte(stripped), &payload); err == nil {
			if items, ok := payload.([]any); ok {
				for _, item := range items {
					if text, ok := item.(string); ok {
						push(text)
					}
				}
				return normalized
			}
		}
	}

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "-") || strings.HasPrefix(line, "*") {
			line = strings.TrimSpace(line[1:])
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		push(fields[0])
	}
	return normalized
}

// codexPinnedArgs are the flags buildRuntimeCommand sets itself (model, working root,
// sandbox, approval, JSON output): an admin's copy is dropped, with its value when
// the flag takes one (true).
var codexPinnedArgs = map[string]bool{
	"exec": false, "--json": false, "--experimental-json": false, "--skip-git-repo-check": false,
	"-m": true, "--model": true, "-C": true, "--cd": true, "--cwd": true,
	"-s": true, "--sandbox": true, "--sandbox-mode": true, "-a": true, "--ask-for-approval": true, "--approval-mode": true,
}

// codexAllowedArgs are the other flags codex_args may pass, each with the values it
// may take (nil: a switch). Anything else is refused.
var codexAllowedArgs = map[string][]string{
	"--ephemeral": nil, "--strict-config": nil, "--oss": nil,
	"--color": {"always", "never", "auto"}, "--local-provider": {"lmstudio", "ollama"},
}

// sanitizeCodexArgs checks the admin-set codex_args (POST /api/settings), which
// reach `codex exec` on the platform profile only. It is an allow-list: codex flags
// can widen what a run may touch (--dangerously-bypass-approvals-and-sandbox/--yolo,
// --dangerously-bypass-hook-trust, --approve-for-me/--not-so-yolo, --add-dir,
// -c/--config overrides such as sandbox_mode, -p/--profile config layers,
// --ignore-rules, -o/--output-last-message writing a file anywhere, --worktree), so
// a flag that is neither pinned nor allowed is refused, never passed (codex-rs
// utils/cli/src/shared_options.rs, exec/src/cli.rs).
func sanitizeCodexArgs(raw string) ([]string, error) {
	fields, err := splitShellArgs(raw)
	if err != nil {
		return nil, Invalid("codex_args: " + err.Error())
	}
	result := []string{}
	for i := 0; i < len(fields); i++ {
		name, value, inline := strings.Cut(fields[i], "=")
		if takesValue, pinned := codexPinnedArgs[name]; pinned {
			if takesValue && !inline {
				i++ // its value is dropped with it
			}
			continue
		}
		allowed, ok := codexAllowedArgs[name]
		switch {
		case !ok:
			return nil, Invalid(fmt.Sprintf("codex_args: %q is not an allowed codex exec flag (allowed: %s)", name, strings.Join(slices.Sorted(maps.Keys(codexAllowedArgs)), ", ")))
		case allowed == nil && inline:
			return nil, Invalid(fmt.Sprintf("codex_args: %s takes no value", name))
		case allowed == nil:
			result = append(result, name)
			continue
		case !inline && i+1 == len(fields):
			return nil, Invalid(fmt.Sprintf("codex_args: %s needs a value", name))
		case !inline:
			i++
			value = fields[i]
		}
		if !slices.Contains(allowed, value) {
			return nil, Invalid(fmt.Sprintf("codex_args: %s takes one of %s, not %q", name, strings.Join(allowed, ", "), value))
		}
		result = append(result, name+"="+value)
	}
	return result, nil
}

type planCommandResult struct {
	Summary   string
	Reasoning *string
	Steps     []PlanStep
}

func callAgentForPlan(dataDir string, runtime string, model string, workspacePath string, prompt string) (*planCommandResult, error) {
	commandArgs, err := buildRuntimeCommand(dataDir, runtime, model, workspacePath, prompt)
	if err != nil {
		return nil, err
	}
	execution := runPlanningCommand(workspacePath, planningCommandTimeout, commandArgs)
	text := execution.Output
	for _, line := range strings.Split(text, "\n") {
		if parsed, ok := parsePlanJSON(strings.TrimSpace(line)); ok {
			return parsed, nil
		}
	}
	if parsed, ok := parsePlanJSON(text); ok {
		return parsed, nil
	}
	summary := fallbackCommandSummary("Planning", execution, 500)
	return &planCommandResult{Summary: summary, Steps: []PlanStep{}}, nil
}

func runPlanningCommand(workspacePath string, timeout time.Duration, commandArgs []string) *commandRunResult {
	return runManagedCommandWithFallback(workspacePath, timeout, commandArgs)
}

// runManagedCommandWithFallback starts a planning or probe child through the Rust core's
// run-managed-command, which is the only place a run-* child's environment is built
// (rust-core/src/childenv.rs: the daemon's environment minus every XMUSTARD_* variable
// and every credential-shaped value). There is no Go fallback that execs the child
// directly: the daemon cannot serve without the core, and a direct exec would inherit the
// daemon's whole environment, including its tokens, so it would be a path around the one
// enforced policy this item ships. A core failure (a missing binary, a refused helper
// slot, an oversized result, a decode error) is reported as the command's failure, never
// retried past the scrub.
func runManagedCommandWithFallback(workspacePath string, timeout time.Duration, commandArgs []string) *commandRunResult {
	ctxTimeout := timeout + planningRustCoreBuffer
	if ctxTimeout < timeout {
		ctxTimeout = timeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	result, err := runManagedCommand(ctx, workspacePath, durationSeconds(timeout), commandArgs)
	if err != nil {
		return &commandRunResult{Err: fmt.Errorf("the bounded command runner failed; the command did not run: %w", err)}
	}
	return managedCommandResultToRunResult(result)
}

type commandRunResult struct {
	Output   string
	ExitCode *int
	TimedOut bool
	Err      error
}

func managedCommandResultToRunResult(result *rustcore.ManagedCommandResult) *commandRunResult {
	var err error
	if !result.Success && !result.TimedOut {
		err = fmt.Errorf("managed command failed")
	}
	return &commandRunResult{
		Output:   combineCommandOutput(result.StdoutExcerpt, result.StderrExcerpt),
		ExitCode: result.ExitCode,
		TimedOut: result.TimedOut,
		Err:      err,
	}
}

func combineCommandOutput(stdout string, stderr string) string {
	stdout = strings.TrimSpace(stdout)
	stderr = strings.TrimSpace(stderr)
	switch {
	case stdout == "":
		return stderr
	case stderr == "":
		return stdout
	default:
		return stdout + "\n" + stderr
	}
}

func durationSeconds(timeout time.Duration) int {
	if timeout <= 0 {
		return 1
	}
	seconds := int(timeout / time.Second)
	if timeout%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		return 1
	}
	return seconds
}

func fallbackCommandSummary(action string, result *commandRunResult, limit int) string {
	text := strings.TrimSpace(result.Output)
	if text != "" {
		if limit > 0 && len(text) > limit {
			text = strings.TrimSpace(text[:limit])
		}
		return text
	}
	if result.TimedOut {
		return action + " timed out"
	}
	if result.ExitCode != nil {
		return fmt.Sprintf("%s failed with exit code %d", action, *result.ExitCode)
	}
	if result.Err != nil {
		return fmt.Sprintf("%s failed: %v", action, result.Err)
	}
	return action + " produced no structured output"
}

func splitShellArgs(raw string) ([]string, error) {
	args := []string{}
	var current strings.Builder
	tokenStarted := false
	inSingle := false
	inDouble := false
	escaped := false

	flush := func() {
		if tokenStarted {
			args = append(args, current.String())
			current.Reset()
			tokenStarted = false
		}
	}

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			current.WriteByte(ch)
			tokenStarted = true
			escaped = false
			continue
		}
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
				continue
			}
			current.WriteByte(ch)
			tokenStarted = true
		case inDouble:
			switch ch {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			default:
				current.WriteByte(ch)
				tokenStarted = true
			}
		default:
			switch ch {
			case ' ', '\t', '\n', '\r':
				flush()
			case '\'':
				inSingle = true
				tokenStarted = true
			case '"':
				inDouble = true
				tokenStarted = true
			case '\\':
				escaped = true
				tokenStarted = true
			default:
				current.WriteByte(ch)
				tokenStarted = true
			}
		}
	}
	if escaped {
		return nil, fmt.Errorf("unterminated escape sequence")
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unclosed quote")
	}
	flush()
	return args, nil
}

func parsePlanJSON(text string) (*planCommandResult, bool) {
	if !strings.HasPrefix(strings.TrimSpace(text), "{") {
		return nil, false
	}
	var payload struct {
		Summary   string     `json:"summary"`
		Reasoning *string    `json:"reasoning"`
		Steps     []PlanStep `json:"steps"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return nil, false
	}
	if strings.TrimSpace(payload.Summary) == "" {
		return nil, false
	}
	return &planCommandResult{Summary: payload.Summary, Reasoning: payload.Reasoning, Steps: payload.Steps}, true
}

func buildPlanningPrompt(packet *IssueContextPacket) string {
	evidenceLines := []string{}
	for _, evidence := range packet.EvidenceBundle[:min(len(packet.EvidenceBundle), 5)] {
		line := "  - " + evidence.Path
		if evidence.Line != nil {
			line += fmt.Sprintf(":%d", *evidence.Line)
		}
		if evidence.Excerpt != nil && strings.TrimSpace(*evidence.Excerpt) != "" {
			line += " - " + strings.TrimSpace(*evidence.Excerpt)
		}
		evidenceLines = append(evidenceLines, line)
	}
	fixLines := []string{}
	for _, fix := range packet.RecentFixes[:min(len(packet.RecentFixes), 3)] {
		fixLines = append(fixLines, fmt.Sprintf("  - %s (%s)", fix.Summary, fix.Status))
	}
	return fmt.Sprintf(`You are a bug fixing assistant. Generate a structured plan to address the following issue.

ISSUE: %s
Title: %s
Severity: %s
Summary: %s
Impact: %s

Evidence:
%s

Recent fixes for context:
%s

Your task is to generate a concise fix plan. Consider:
1. What files need to be modified
2. What the actual fix should be
3. What tests should be added or updated
4. What risks this fix might introduce

Respond with a JSON object containing:
{
  "summary": "Brief one-line summary of the fix approach",
  "reasoning": "Brief explanation of why this approach was chosen",
  "steps": [
    {
      "step_id": "step_1",
      "description": "What to do in this step",
      "estimated_impact": "low|medium|high",
      "files_affected": ["file1.py", "file2.py"],
      "risks": ["risk1", "risk2"]
    }
  ]
}`, packet.Issue.BugID, packet.Issue.Title, packet.Issue.Severity,
		fallbackString(firstNonEmptyPtr(packet.Issue.Summary), "No summary provided"),
		fallbackString(firstNonEmptyPtr(packet.Issue.Impact), "No impact provided"),
		strings.Join(evidenceLines, "\n"),
		strings.Join(fixLines, "\n"))
}

func saveRunRecord(dataDir string, run runRecord) error {
	// Durable, restart-safe mirror revision: bump past whatever is already persisted
	// (and past the caller's in-memory value), so the PG mirror's monotonic guard
	// survives a process restart instead of resetting to a process-local zero and
	// suppressing updates for existing runs (XM-PRO-004).
	prev := run.MirrorRevision
	if existing, err := loadRun(dataDir, run.WorkspaceID, run.RunID); err == nil && existing != nil && existing.MirrorRevision > prev {
		prev = existing.MirrorRevision
	}
	run.MirrorRevision = prev + 1
	if err := writeJSON(filepath.Join(dataDir, "workspaces", run.WorkspaceID, "runs", run.RunID+".json"), run); err != nil {
		return err
	}
	// JSON is the source of truth (written above). Mirror into the queryable PG
	// index inline so run plans/status are queryable immediately — best-effort,
	// never fails the mutation (no-op unless XMUSTARD_PG_DSN is set).
	pgInlineUpsertRun(run)
	return nil
}

func appendRunActivityWithActor(dataDir string, workspaceID string, issueID string, runID string, action string, summary string, actor activityActor, details map[string]any) error {
	createdAt := nowUTC()
	record := activityRecord{
		ActivityID:  hashID(workspaceID, "run", runID, action, createdAt),
		WorkspaceID: workspaceID,
		EntityType:  "run",
		EntityID:    runID,
		Action:      action,
		Summary:     summary,
		Actor:       actor,
		Details:     details,
		CreatedAt:   createdAt,
	}
	record.IssueID = &issueID
	record.RunID = &runID
	return writeActivityRecord(dataDir, workspaceID, record)
}

func summarizeRunOutput(runtime string, output string) map[string]any {
	eventCount := 0
	toolEventCount := 0
	var sessionID any
	var lastEventType any
	textChunks := []string{}
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			continue
		}
		eventCount++
		if eventType, ok := payload["type"].(string); ok {
			lastEventType = eventType
			if eventType == "tool_use" {
				toolEventCount++
			}
		}
		if sessionID == nil {
			sessionID = payload["sessionID"]
			if sessionID == nil {
				sessionID = payload["session_id"]
			}
		}
		if text := extractRunText(payload); strings.TrimSpace(text) != "" {
			textChunks = append(textChunks, strings.TrimSpace(text))
		}
	}
	excerpt := strings.TrimSpace(strings.Join(textChunks, "\n"))
	if len(excerpt) > 1400 {
		excerpt = strings.TrimSpace(excerpt[:1400]) + "..."
	}
	var excerptValue any
	if excerpt != "" {
		excerptValue = excerpt
	}
	return map[string]any{
		"runtime":          runtime,
		"session_id":       sessionID,
		"event_count":      eventCount,
		"tool_event_count": toolEventCount,
		"last_event_type":  lastEventType,
		"text_excerpt":     excerptValue,
	}
}

func extractRunText(payload map[string]any) string {
	if direct, ok := payload["text"].(string); ok && strings.TrimSpace(direct) != "" {
		return direct
	}
	if part, ok := payload["part"].(map[string]any); ok {
		if text, ok := part["text"].(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	if message, ok := payload["message"].(map[string]any); ok {
		if text, ok := message["text"].(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

func calculateRunMetrics(run runRecord, outputLength int) RunMetrics {
	inputTokens := estimateTokens(run.Prompt)
	outputTokens := estimateTokens(outputLength)
	durationMS := 0
	if run.StartedAt != nil && run.CompletedAt != nil {
		if start, err := time.Parse(time.RFC3339Nano, strings.ReplaceAll(*run.StartedAt, "Z", "+00:00")); err == nil {
			if end, err := time.Parse(time.RFC3339Nano, strings.ReplaceAll(*run.CompletedAt, "Z", "+00:00")); err == nil {
				durationMS = int(end.Sub(start).Milliseconds())
			}
		}
	}
	return RunMetrics{
		RunID:         run.RunID,
		WorkspaceID:   run.WorkspaceID,
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		EstimatedCost: calculateCost(run.Model, inputTokens, outputTokens),
		DurationMS:    durationMS,
		Model:         run.Model,
		Runtime:       run.Runtime,
		CalculatedAt:  nowUTC(),
	}
}

func saveRunMetricsRecord(dataDir string, metrics RunMetrics) error {
	return writeJSON(filepath.Join(dataDir, "metrics", metrics.RunID+".json"), metrics)
}

func estimateTokens(value any) int {
	switch typed := value.(type) {
	case int:
		if typed < 0 {
			return 1
		}
		if typed/4 < 1 {
			return 1
		}
		return typed / 4
	case string:
		if len(typed)/4 < 1 {
			return 1
		}
		return len(typed) / 4
	default:
		return 1
	}
}

func calculateCost(model string, inputTokens int, outputTokens int) float64 {
	inputPer1K := 0.01
	outputPer1K := 0.03
	switch model {
	case "gpt-5.4-mini":
		inputPer1K = 0.005
		outputPer1K = 0.015
	case "gpt-5.3-codex":
		inputPer1K = 0.02
		outputPer1K = 0.06
	case "gpt-5.3-codex-spark":
		inputPer1K = 0.015
		outputPer1K = 0.045
	case "gpt-5.2-codex":
		inputPer1K = 0.025
		outputPer1K = 0.075
	}
	return roundCost((float64(inputTokens)/1000)*inputPer1K + (float64(outputTokens)/1000)*outputPer1K)
}

func shellPreview(command []string) string {
	parts := make([]string, 0, len(command))
	for _, part := range command {
		if strings.ContainsAny(part, " \t\n\"'") {
			parts = append(parts, strconvQuote(part))
		} else {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " ")
}

func strconvQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
