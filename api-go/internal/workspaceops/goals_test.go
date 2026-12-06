package workspaceops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoalLifecycleEvidenceGateAndContext(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)

	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:                "Implement one-day goal ledger",
		Objective:            "Add durable goal tracking with evidence-gated completion.",
		AcceptanceCriteria:   []string{"Goal can be created", "Complete is blocked without verification"},
		CurrentTranche:       "Backend proof slice",
		AllowedSurface:       []string{"api-go/internal/workspaceops/goals.go"},
		VerificationCommands: []string{"go test ./internal/workspaceops -run Goal -count=1"},
		RuntimePreference:    "opencode",
		PreferredModel:       "qwen3-coder",
		ResumptionNotes:      "Keep markdown as a projection only.",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if created.GoalID == "" || created.Status != GoalStatusDraft {
		t.Fatalf("unexpected created goal: %#v", created)
	}

	goals, err := ListGoals(dataDir, workspaceID)
	if err != nil {
		t.Fatalf("list goals: %v", err)
	}
	if len(goals) != 1 || goals[0].GoalID != created.GoalID {
		t.Fatalf("unexpected goals: %#v", goals)
	}

	if _, err := os.Stat(filepath.Join(dataDir, "workspaces", workspaceID, "goals", created.GoalID+".md")); err != nil {
		t.Fatalf("expected generated ledger: %v", err)
	}

	if _, err := UpdateGoalStatus(dataDir, workspaceID, created.GoalID, GoalStatusUpdateRequest{Status: GoalStatusComplete}); err == nil {
		t.Fatalf("expected completion without verification to fail")
	}

	iteration, err := AppendGoalIteration(dataDir, workspaceID, created.GoalID, GoalIterationAppendRequest{
		Role:         "verifier",
		Summary:      "Ran focused goal tests.",
		Outcome:      "pass",
		Runtime:      "manual",
		FilesTouched: []string{"api-go/internal/workspaceops/goals.go", "api-go/internal/workspaceops/goals_test.go"},
		Evidence: []GoalEvidence{{
			Kind:    "verification",
			Label:   "Focused Go goal tests",
			Command: "go test ./internal/workspaceops -run Goal -count=1",
			Outcome: "pass",
		}},
	})
	if err != nil {
		t.Fatalf("append iteration: %v", err)
	}
	if iteration.IterationID == "" || len(iteration.Evidence) != 1 {
		t.Fatalf("unexpected iteration: %#v", iteration)
	}

	completed, err := UpdateGoalStatus(dataDir, workspaceID, created.GoalID, GoalStatusUpdateRequest{Status: GoalStatusComplete})
	if err != nil {
		t.Fatalf("complete with verification: %v", err)
	}
	if completed.Status != GoalStatusComplete || completed.CompletedAt == nil {
		t.Fatalf("goal not completed: %#v", completed)
	}
	if completed.VerificationStatus != GoalVerificationPass {
		t.Fatalf("a passing verification should report pass, got %q", completed.VerificationStatus)
	}

	ledger, err := ReadGoalLedger(dataDir, workspaceID, created.GoalID)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if !strings.Contains(ledger, "Goal Ledger") || !strings.Contains(ledger, "Focused Go goal tests") {
		t.Fatalf("ledger missing expected content:\n%s", ledger)
	}

	packet, err := BuildGoalContextPacket(dataDir, workspaceID, created.GoalID)
	if err != nil {
		t.Fatalf("context packet: %v", err)
	}
	if !strings.Contains(packet, "Worker output is proposal/evidence") || !strings.Contains(packet, "Allowed Surface") {
		t.Fatalf("context packet missing guardrails:\n%s", packet)
	}
}

// WS-N27: a failed verification step blocks completion outright, even with a
// skip reason, and no approval path can wave a real failure through.
func TestGoalFailedVerificationBlocksCompletion(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)
	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:     "Red suite goal",
		Objective: "A failing verification step must block completion.",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if _, err := AppendGoalIteration(dataDir, workspaceID, created.GoalID, GoalIterationAppendRequest{
		Role:    "verifier",
		Summary: "The suite failed on a regression.",
		Evidence: []GoalEvidence{{
			Kind:    "test",
			Command: "go test ./...",
			Outcome: "failed",
		}},
	}); err != nil {
		t.Fatalf("append iteration: %v", err)
	}
	if _, err := UpdateGoalStatus(dataDir, workspaceID, created.GoalID, GoalStatusUpdateRequest{
		Status:                    GoalStatusComplete,
		VerificationSkippedReason: "we know it is red",
	}); err == nil {
		t.Fatalf("a failed verification step must block completion")
	}
	goal, err := GetGoal(dataDir, workspaceID, created.GoalID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if goal.VerificationStatus != GoalVerificationFail {
		t.Fatalf("a failed step should report fail, got %q", goal.VerificationStatus)
	}
}

// WS-N27: a skip reason is not an approval. It is recorded as audit evidence,
// the goal stays blocked and unverified, and it never reaches complete on the
// skip alone.
func TestGoalSkipReasonDoesNotCompleteTheGoal(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)

	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:     "Document goal skip",
		Objective: "Record a human verification skip reason.",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}

	blocked, err := UpdateGoalStatus(dataDir, workspaceID, created.GoalID, GoalStatusUpdateRequest{
		Status:                    GoalStatusComplete,
		VerificationSkippedReason: "Demo-only documentation slice; no runtime command applies.",
	})
	if err != nil {
		t.Fatalf("skip reason: %v", err)
	}
	if blocked.Status != GoalStatusBlocked {
		t.Fatalf("a skip reason must leave the goal blocked, got %q", blocked.Status)
	}
	if blocked.CompletedAt != nil {
		t.Fatalf("a skipped goal must not carry completed_at: %#v", blocked)
	}
	if blocked.VerificationStatus != GoalVerificationUnverified {
		t.Fatalf("a skipped goal must stay unverified, got %q", blocked.VerificationStatus)
	}
	var sawSkip, sawAudit bool
	for _, e := range blocked.Evidence {
		if e.Kind == "verification-skip" && strings.Contains(e.Notes, "Demo-only") {
			sawSkip = true
		}
		if e.Kind == "goal-audit" {
			sawAudit = true
		}
	}
	if !sawSkip || !sawAudit {
		t.Fatalf("skip and audit evidence not recorded: %#v", blocked.Evidence)
	}

	// Only a human approver's approval completes it, and it stays unverified.
	approved, err := ApproveGoal(dataDir, workspaceID, created.GoalID, GoalApproval{
		Approver:  "alice",
		Owner:     "alice",
		Assurance: "user_presence",
		Note:      "reviewed the docs slice",
	}, "docs-only")
	if err != nil {
		t.Fatalf("approve goal: %v", err)
	}
	if approved.Status != GoalStatusComplete || approved.CompletedAt == nil {
		t.Fatalf("a human approval should complete the goal: %#v", approved)
	}
	if approved.VerificationStatus != GoalVerificationUnverified {
		t.Fatalf("approval must not manufacture a pass: %q", approved.VerificationStatus)
	}
}
