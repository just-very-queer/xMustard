package main

import (
	"net/http"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// WS-N27: completing a skipped goal needs a human approver. Open mode (no
// credentials) is one indistinguishable local identity, so it cannot record an
// approval: the route refuses `human_approved` with 403 before any core call.
func TestGoalHumanApprovalRefusedInOpenMode(t *testing.T) {
	t.Setenv("XMUSTARD_PLATFORM", "1")
	srv, _ := newRouteServer(t)
	base := srv.URL + "/api/workspaces/wsGoalApprove"
	code, out := sendJSON(t, "PATCH", base+"/goals/g1/status",
		"", `{"status":"complete","verification_skipped_reason":"docs only","human_approved":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("want 403 for an open-mode approval, got %d %v", code, out)
	}
	if reason, _ := out["reason"].(string); reason != "human_approver_required" {
		t.Fatalf("want human_approver_required, got %v", out)
	}
	if !strings.Contains(errText(out), "open mode cannot approve") {
		t.Fatalf("the refusal should name open mode, got %v", out)
	}
}

func errText(out map[string]any) string {
	s, _ := out["error"].(string)
	return s
}

// WS-N27: a withheld approval is a denied transition, so it leaves an audit
// event like the other human-approval refusals. A goal approval is a discrete
// decision, not request-flood traffic, so its refusal is recorded under its own
// non-throttled action: an earlier denial in the same second cannot mask it, and
// the test needs no wait.
func TestGoalHumanApprovalRefusalIsAudited(t *testing.T) {
	t.Setenv("XMUSTARD_PLATFORM", "1")
	srv, dir := newRouteServer(t)
	base := srv.URL + "/api/workspaces/wsGoalAudit"
	// Prime the throttled "denied" stream so a refusal that shared it would be
	// dropped: the goal approval's event must survive anyway.
	workspaceops.RecordAuthAudit(dir, workspaceops.AuthAuditEvent{Action: "denied", Actor: "someone", Detail: "another denied request"})
	code, out := sendJSON(t, "PATCH", base+"/goals/g1/status",
		"", `{"status":"complete","human_approved":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("want 403 for an open-mode approval, got %d %v", code, out)
	}
	audited := false
	for _, ev := range workspaceops.ListAuthAudit(dir, 0) {
		if ev.Action == workspaceops.AuthAuditApprovalDenied && strings.Contains(ev.Detail, "goal approval refused") {
			audited = true
		}
	}
	if !audited {
		t.Fatal("the refused goal approval left no auth audit event")
	}
}

// WS-N27: human_approved with a status other than complete is a contradictory
// body: it would otherwise approve-and-complete a goal while the caller asked
// for another status. It is refused before any core call.
func TestGoalHumanApprovalRequiresCompleteStatus(t *testing.T) {
	t.Setenv("XMUSTARD_PLATFORM", "1")
	srv, dir := newRouteServer(t)
	human, err := workspaceops.MintIdentityToken(dir, "alice", workspaceops.RoleHumanApprover, 0, nil,
		workspaceops.TokenIdentity{Owner: "alice", Kind: workspaceops.PrincipalHuman})
	if err != nil {
		t.Fatal(err)
	}
	base := srv.URL + "/api/workspaces/wsGoalApproveStatus"
	code, out := sendJSON(t, "PATCH", base+"/goals/g1/status", human,
		`{"status":"active","human_approved":true}`)
	if code != http.StatusBadRequest {
		t.Fatalf("want 400 for human_approved with status active, got %d %v", code, out)
	}
	if reason, _ := out["reason"].(string); reason != "human_approval_requires_complete" {
		t.Fatalf("want human_approval_requires_complete, got %v", out)
	}
}

// A human-approver token on a non-approver principal is still refused: only
// kind human with the human-approver role may record a goal approval.
func TestGoalHumanApprovalRefusedForNonHumanPrincipal(t *testing.T) {
	t.Setenv("XMUSTARD_PLATFORM", "1")
	srv, dir := newRouteServer(t)
	raw, err := workspaceops.MintToken(dir, "bot", "proposer+human-approver")
	if err != nil {
		t.Fatal(err)
	}
	base := srv.URL + "/api/workspaces/wsGoalApprove2"
	code, out := sendJSON(t, "PATCH", base+"/goals/g1/status", raw,
		`{"status":"complete","human_approved":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("want 403 for an agent-kind approval, got %d %v", code, out)
	}
	if reason, _ := out["reason"].(string); reason != "human_approver_required" {
		t.Fatalf("want human_approver_required, got %v", out)
	}
}
