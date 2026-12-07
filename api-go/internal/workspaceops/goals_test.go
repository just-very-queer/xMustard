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

	// Only a human approver's authenticated token completes it, and it stays
	// unverified. The approver is not asserted: the token must resolve against the
	// data dir's token store.
	token := mintGoalApprover(t, dataDir, "alice", "alice")
	approved, err := ApproveGoal(dataDir, workspaceID, created.GoalID, token, TokenBearer, "docs-only")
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

// WS-N27: a failed verification step blocks an approval outright — the human
// decision completes a skipped/unverified goal, never a red suite — and the
// record keeps its `fail` label.
func TestGoalApprovalCannotOverrideAFailedStep(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)
	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:     "Red suite approval",
		Objective: "A human approval must not wave a failing suite through.",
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
	token := mintGoalApprover(t, dataDir, "alice", "alice")
	if _, err := ApproveGoal(dataDir, workspaceID, created.GoalID, token, TokenBearer, "ship it"); err == nil {
		t.Fatalf("an approval must not complete a goal whose suite is red")
	}
	goal, err := GetGoal(dataDir, workspaceID, created.GoalID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if goal.Status == GoalStatusComplete {
		t.Fatalf("the goal must not be complete: %#v", goal)
	}
	if goal.VerificationStatus != GoalVerificationFail {
		t.Fatalf("a failed step should stay labelled fail, got %q", goal.VerificationStatus)
	}
	if len(goal.Approvals) != 0 {
		t.Fatalf("no approval should be recorded on a refusal: %#v", goal.Approvals)
	}
	// The refusal leaves a durable goal-audit item (the audit the brief asks for).
	if !hasAudit(goal, "Approval withheld") {
		t.Fatalf("a refused approval should record a goal-audit item: %#v", goal.Evidence)
	}
}

// WS-N27: a proposer cannot approve a goal it created, and the creator is
// stamped from the request, not asserted by a body field.
func TestGoalSelfApprovalIsRefusedAtTheShim(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)
	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:     "Own work goal",
		Objective: "A proposer must not approve its own goal.",
		CreatedBy: "alice",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	if created.CreatedBy != "alice" {
		t.Fatalf("created_by not carried through: %#v", created)
	}
	if _, err := UpdateGoalStatus(dataDir, workspaceID, created.GoalID, GoalStatusUpdateRequest{
		Status:                    GoalStatusComplete,
		VerificationSkippedReason: "no command applies",
	}); err != nil {
		t.Fatalf("skip status: %v", err)
	}
	// The same principal — and a second token of the same owner — cannot approve.
	for _, id := range []string{"alice", "alice-laptop"} {
		token := mintGoalApprover(t, dataDir, id, "alice")
		if _, err := ApproveGoal(dataDir, workspaceID, created.GoalID, token, TokenBearer, "mine"); err == nil {
			t.Fatalf("principal %q (owner alice) must not approve the goal it proposed", id)
		}
	}
}

// mintGoalApprover mints a human approver token under id whose owner is owner.
func mintGoalApprover(t *testing.T, dataDir, id, owner string) string {
	t.Helper()
	raw, err := MintIdentityToken(dataDir, id, RoleHumanApprover, 0, nil,
		TokenIdentity{Owner: owner, Kind: PrincipalHuman})
	if err != nil {
		t.Fatalf("mint approver %q: %v", id, err)
	}
	return raw
}

// hasAudit reports whether the goal carries a goal-audit item with label.
func hasAudit(goal *GoalRecord, label string) bool {
	for _, e := range goal.Evidence {
		if e.Kind == "goal-audit" && e.Label == label {
			return true
		}
	}
	return false
}

// WS-N27 blocking finding, round 4: an approval's request carries the approver's raw
// bearer token, so it must reach the core over a pipe, never through a file under the
// system temp dir where a same-user agent process could read it or a crash could leave
// it behind. The stub core scans the temp dir while the Go call is blocked in it, and
// confirms the request arrived on its standard input.
func TestGoalApprovalNeverWritesTheTokenToATempFile(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)
	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:     "Approval transport",
		Objective: "Prove the approval token never touches a temp file.",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	token := mintGoalApprover(t, dataDir, "alice", "alice")

	probeDir := t.TempDir()
	resultPath := filepath.Join(t.TempDir(), "stub-result")
	// The stub reads its request from stdin, checks it names the token source, then
	// scans the child's TMPDIR for the token. It reports "stdin" only when the
	// request arrived on stdin and no file under TMPDIR holds the token.
	script := `#!/bin/sh
payload=$(cat)
seen=stdin
case "$payload" in
  *"\"token_source\":\"$XM_SOURCE\""*) ;;
  *) seen=bogus-source ;;
esac
if grep -rlsF -- "$XM_TOKEN" "$XM_PROBE" >/dev/null 2>&1; then
  seen=token-in-temp-file
fi
printf '%s' "$seen" > "$XM_RESULT"
echo '{"goal_id":"` + created.GoalID + `","status":"blocked"}'
`
	core := filepath.Join(t.TempDir(), "xmustard-core")
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	t.Setenv("TMPDIR", probeDir)
	t.Setenv("XM_TOKEN", token)
	t.Setenv("XM_PROBE", probeDir)
	t.Setenv("XM_RESULT", resultPath)

	for _, source := range []string{TokenBearer, TokenTyped} {
		t.Setenv("XM_SOURCE", source)
		if _, err := ApproveGoal(dataDir, workspaceID, created.GoalID, token, source, "reviewed"); err != nil {
			t.Fatalf("approve over %s: %v", source, err)
		}
		got, err := os.ReadFile(resultPath)
		if err != nil {
			t.Fatalf("stub result (%s): %v", source, err)
		}
		if string(got) != "stdin" {
			t.Fatalf("%s approval: the core saw %q, want a request on stdin and no token in a temp file", source, got)
		}
	}
}

// WS-N27: the reserved bookkeeping kinds are refused as caller evidence, so a
// proposer cannot forge a skip or approval through an iteration.
func TestGoalIterationRefusesReservedEvidenceKinds(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, true)
	created, err := CreateGoal(dataDir, workspaceID, GoalCreateRequest{
		Title:     "Reserved kinds",
		Objective: "A caller may not write the runtime's own gate records.",
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	for _, kind := range []string{"goal-approval", "goal-audit", "verification-skip"} {
		_, err := AppendGoalIteration(dataDir, workspaceID, created.GoalID, GoalIterationAppendRequest{
			Role:     "proposer",
			Summary:  "trying a reserved bookkeeping kind",
			Evidence: []GoalEvidence{{Kind: kind, Outcome: "approve"}},
		})
		if err == nil {
			t.Fatalf("evidence kind %q must be refused", kind)
		}
	}
}
