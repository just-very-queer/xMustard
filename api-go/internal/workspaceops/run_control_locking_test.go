package workspaceops

import (
	"path/filepath"
	"sync"
	"testing"
)

// A concurrent retry must not start two workers against the same origin run. Without
// the per-origin claim, both callers pass the terminal-state check and both save a
// fresh queued record; with it, exactly one retry claims the origin while its retry is
// still in flight and the other refuses. The first retry is deliberately slow so the
// losers see it non-terminal (the rule is "one live retry", not "one retry ever").
func TestRetryRunClaimsOriginUnderTheLock(t *testing.T) {
	dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
	opencodeBin := writeFakeOpencode(t)
	if err := writeJSON(filepath.Join(dataDir, "settings.json"), appSettings{
		LocalAgentType: "opencode",
		OpencodeBin:    &opencodeBin,
	}); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	origin := runRecord{
		RunID:          "run-retry-once",
		WorkspaceID:    workspaceID,
		IssueID:        issueID,
		Runtime:        "opencode",
		Model:          "fake/test-model",
		Status:         "completed",
		Title:          "opencode:" + issueID,
		Prompt:         "slow retry",
		Command:        []string{opencodeBin, "run", "--format", "json", "slow retry"},
		CommandPreview: "opencode run",
		LogPath:        filepath.Join(repoRoot, "run-retry-once.log"),
		OutputPath:     filepath.Join(repoRoot, "run-retry-once.out.json"),
		CreatedAt:      "2026-04-14T10:06:00Z",
	}
	if err := saveRunRecord(dataDir, origin); err != nil {
		t.Fatalf("save origin run: %v", err)
	}

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	var firstErr error
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := RetryRun(dataDir, workspaceID, origin.RunID)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				successes++
			} else if firstErr == nil {
				firstErr = err
			}
		}()
	}
	wg.Wait()

	if successes != 1 {
		t.Fatalf("expected exactly one retry to claim the origin, got %d (first error: %v)", successes, firstErr)
	}
	// The losers are refused with a typed conflict (the origin already has a retry in
	// flight), not a plain 500.
	if de, ok := AsDomainError(firstErr); !ok || de.Class != ClassConflict {
		t.Fatalf("a losing retry must be a ClassConflict, got %v (%T)", firstErr, firstErr)
	}

	// The origin must still be terminal and unmodified; nothing was claimed on it.
	restored, err := ReadRun(dataDir, workspaceID, origin.RunID)
	if err != nil {
		t.Fatalf("read origin after retry: %v", err)
	}
	if restored.Status != "completed" {
		t.Fatalf("origin run must keep its terminal status after a retry, got %q", restored.Status)
	}

	// Exactly one retried run was created beside the origin, and it names the origin.
	runs, err := listRuns(dataDir, workspaceID)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	retried := 0
	for _, run := range runs {
		if run.RunID != origin.RunID && run.IssueID == issueID {
			retried++
			if run.RetryOf == nil || *run.RetryOf != origin.RunID {
				t.Fatalf("retried run must name its origin, got %#v", run.RetryOf)
			}
			// The retry's worker writes into the data dir until it finalizes; wait for it
			// to reach a terminal state (not just for the process slot, which may not be
			// taken yet) so TempDir cleanup does not race a live goroutine.
			waitForRunStatus(t, dataDir, workspaceID, run.RunID, "completed")
			waitForRunCleanup(t, run.RunID)
		}
	}
	if retried != 1 {
		t.Fatalf("expected exactly one retried run, got %d", retried)
	}
}

// A finished retry does not block the next one: RetryOf is lineage, so a run that was
// retried once can be retried again after that retry reached a terminal state. The
// earlier rule ("one retry ever per origin") would answer 409 here.
func TestRetryRunAllowsASecondRetryAfterTheFirstFinishes(t *testing.T) {
	dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
	opencodeBin := writeFakeOpencode(t)
	if err := writeJSON(filepath.Join(dataDir, "settings.json"), appSettings{
		LocalAgentType: "opencode",
		OpencodeBin:    &opencodeBin,
	}); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	origin := runRecord{
		RunID:          "run-retry-twice",
		WorkspaceID:    workspaceID,
		IssueID:        issueID,
		Runtime:        "opencode",
		Model:          "fake/test-model",
		Status:         "failed",
		Title:          "opencode:" + issueID,
		Prompt:         "normal retry",
		Command:        []string{opencodeBin, "run", "--format", "json"},
		CommandPreview: "opencode run",
		LogPath:        filepath.Join(repoRoot, "run-retry-twice.log"),
		OutputPath:     filepath.Join(repoRoot, "run-retry-twice.out.json"),
		CreatedAt:      "2026-04-14T10:06:00Z",
	}
	if err := saveRunRecord(dataDir, origin); err != nil {
		t.Fatalf("save origin run: %v", err)
	}

	first, err := RetryRun(dataDir, workspaceID, origin.RunID)
	if err != nil {
		t.Fatalf("first retry: %v", err)
	}
	waitForRunStatus(t, dataDir, workspaceID, first.RunID, "completed")
	waitForRunCleanup(t, first.RunID)

	second, err := RetryRun(dataDir, workspaceID, origin.RunID)
	if err != nil {
		t.Fatalf("a retry of a finished retry must be allowed, got %v", err)
	}
	if second.RunID == first.RunID {
		t.Fatalf("the second retry must be a distinct run, got %s twice", first.RunID)
	}
	if second.RetryOf == nil || *second.RetryOf != origin.RunID {
		t.Fatalf("the second retry must still name the origin, got %#v", second.RetryOf)
	}
	waitForRunStatus(t, dataDir, workspaceID, second.RunID, "completed")
	waitForRunCleanup(t, second.RunID)
}

// A plan generated while the run is cancelled underneath it must not be written back.
// The agent call is the interleaving point: the callback cancels the run, and the
// save-time re-check under the lock sees the cancel and refuses to persist the plan.
func TestGenerateRunPlanDoesNotClobberAConcurrentCancel(t *testing.T) {
	dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
	opencodeBin := writeFakeOpencode(t)
	if err := writeJSON(filepath.Join(dataDir, "settings.json"), appSettings{
		LocalAgentType: "opencode",
		OpencodeBin:    &opencodeBin,
	}); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	run := runRecord{
		RunID:       "run-plan-cancel",
		WorkspaceID: workspaceID,
		IssueID:     issueID,
		Runtime:     "opencode",
		Model:       "fake/test-model",
		Status:      "planning",
		Title:       "opencode:" + issueID,
		Prompt:      "plan me",
		LogPath:     filepath.Join(repoRoot, "run-plan-cancel.log"),
		OutputPath:  filepath.Join(repoRoot, "run-plan-cancel.out.json"),
		CreatedAt:   "2026-04-14T10:06:00Z",
		Command:     []string{opencodeBin, "run", "--format", "json"},
	}
	if err := saveRunRecord(dataDir, run); err != nil {
		t.Fatalf("save run: %v", err)
	}

	original := planAgentCall
	t.Cleanup(func() { planAgentCall = original })
	planAgentCall = func(dataDir, runtime, model, workspacePath, prompt string) (*planCommandResult, error) {
		// The run is cancelled while the agent is "thinking".
		if _, err := CancelRun(dataDir, workspaceID, run.RunID); err != nil {
			t.Fatalf("cancel during planning: %v", err)
		}
		return &planCommandResult{Summary: "late plan", Steps: []PlanStep{{StepID: "step_1", Description: "x"}}}, nil
	}

	if _, err := GenerateRunPlan(dataDir, workspaceID, run.RunID); err == nil {
		t.Fatalf("a plan generated across a cancel must be refused, not saved")
	}
	stored, err := ReadRun(dataDir, workspaceID, run.RunID)
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	if stored.Status != "cancelled" {
		t.Fatalf("the concurrent cancel must stand, got status %q", stored.Status)
	}
	if stored.Plan != nil {
		t.Fatalf("a refused plan must not be persisted, got %#v", stored.Plan)
	}
}

// A plan for a run that never left the plannable state is generated and saved exactly
// once (the happy path through both lock windows).
func TestGenerateRunPlanSavesWhenTheRunStaysPlannable(t *testing.T) {
	dataDir, workspaceID, issueID, repoRoot := writeIssueContextFixture(t, false)
	opencodeBin := writeFakeOpencode(t)
	if err := writeJSON(filepath.Join(dataDir, "settings.json"), appSettings{
		LocalAgentType: "opencode",
		OpencodeBin:    &opencodeBin,
	}); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	run := runRecord{
		RunID:       "run-plan-ok",
		WorkspaceID: workspaceID,
		IssueID:     issueID,
		Runtime:     "opencode",
		Model:       "fake/test-model",
		Status:      "queued",
		Title:       "opencode:" + issueID,
		Prompt:      "plan me",
		LogPath:     filepath.Join(repoRoot, "run-plan-ok.log"),
		OutputPath:  filepath.Join(repoRoot, "run-plan-ok.out.json"),
		CreatedAt:   "2026-04-14T10:06:00Z",
		Command:     []string{opencodeBin, "run", "--format", "json"},
	}
	if err := saveRunRecord(dataDir, run); err != nil {
		t.Fatalf("save run: %v", err)
	}

	plan, err := GenerateRunPlan(dataDir, workspaceID, run.RunID)
	if err != nil {
		t.Fatalf("generate plan: %v", err)
	}
	if plan.Phase != "awaiting_approval" {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	stored, err := ReadRun(dataDir, workspaceID, run.RunID)
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	if stored.Status != "planning" || stored.Plan == nil || stored.Plan.PlanID != plan.PlanID {
		t.Fatalf("plan was not persisted under the lock: %#v", stored)
	}
}
