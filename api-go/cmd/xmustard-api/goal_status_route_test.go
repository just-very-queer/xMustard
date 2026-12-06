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
