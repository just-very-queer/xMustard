package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// writeGovernanceWorkspace registers a workspace snapshot so the governance routes'
// workspace check passes.
func writeGovernanceWorkspace(t *testing.T, dir, ws string) {
	t.Helper()
	p := filepath.Join(dir, "workspaces", ws, "snapshot.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"workspace_id":"`+ws+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// auditEventWithAction returns the newest event whose Action is action.
func auditEventWithAction(t *testing.T, dir, ws, action string) workspaceops.AuditEvent {
	t.Helper()
	events, err := workspaceops.ListAuditEvents(dir, ws, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Action == action {
			return e
		}
	}
	t.Fatalf("no %s event in %+v", action, events)
	return workspaceops.AuditEvent{}
}

// A policy write and a disposition write each record the authenticated principal as
// the audit event's actor, never a value the caller put in the body. Both routes need
// the human-approver role, so the caller is a minted human approver and the body
// carries a different id in every field a caller could assert.
func TestGovernanceWritesRecordTheAuthenticatedActor(t *testing.T) {
	srv, dir := securityServer(t, exposurePosture{Profile: profilePlatform})
	const ws = "wsActor"
	writeGovernanceWorkspace(t, dir, ws)
	raw, err := workspaceops.MintIdentityToken(dir, "hana", "human-approver", 0, nil,
		workspaceops.TokenIdentity{Kind: workspaceops.PrincipalHuman})
	if err != nil {
		t.Fatal(err)
	}
	base := srv.URL + "/api/workspaces/" + ws

	if code, body := call(t, "PUT", base+"/policy", raw,
		`{"allowed_runtimes":["codex"],"require_plan_approval":true}`, nil); code != http.StatusOK {
		t.Fatalf("PUT policy: want 200, got %d %v", code, body)
	}
	if e := auditEventWithAction(t, dir, ws, "policy.update"); e.Actor != "hana" {
		t.Fatalf("policy.update event actor: want the principal hana, got %q", e.Actor)
	}

	// The disposition body names a reviewer who is not the caller; the event must
	// still name the caller.
	body := `{"disposition":"accepted_risk","exploitability":"none","risk_accepted_by":"someone-else",` +
		`"risk_acceptance_note":"accepted for the test","reviewer":"mallory"}`
	if code, out := call(t, "PUT", base+"/security/findings/f-1/disposition", raw, body, nil); code != http.StatusOK {
		t.Fatalf("PUT disposition: want 200, got %d %v", code, out)
	}
	e := auditEventWithAction(t, dir, ws, "security.disposition.update")
	if e.Actor != "hana" {
		t.Fatalf("disposition event actor: want the principal hana, not the body's reviewer, got %q", e.Actor)
	}
	// The body's reviewer is still stored on the record as given: it is a note about
	// the record, not the identity of the write.
	d, err := workspaceops.GetSecurityDisposition(dir, ws, "f-1")
	if err != nil {
		t.Fatal(err)
	}
	if d.Reviewer != "mallory" || d.RiskAcceptedBy != "someone-else" {
		t.Fatalf("the record's own reviewer and acceptance fields must be stored as given: %+v", d)
	}
}

// Open mode has no principal: the single local identity every unauthenticated caller
// collapses to is the actor, never "system" or a body value.
func TestGovernanceWritesInOpenModeRecordTheLocalIdentity(t *testing.T) {
	srv, dir := securityServer(t, exposurePosture{Profile: profilePlatform})
	const ws = "wsOpen"
	writeGovernanceWorkspace(t, dir, ws)
	base := srv.URL + "/api/workspaces/" + ws
	if code, body := call(t, "PUT", base+"/policy", "", `{"sensitive":true}`, nil); code != http.StatusOK {
		t.Fatalf("PUT policy: want 200 in open mode, got %d %v", code, body)
	}
	if e := auditEventWithAction(t, dir, ws, "policy.update"); e.Actor != workspaceops.OpenModeIdentity {
		t.Fatalf("open-mode policy.update actor: want %q, got %q", workspaceops.OpenModeIdentity, e.Actor)
	}
}
