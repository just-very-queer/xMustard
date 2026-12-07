package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// WS-N27 end to end over HTTP with a real core: a skip reason leaves the goal
// blocked and unverified, and only an authenticated human approver's
// `human_approved` completes it, still labelled unverified (never a fake pass).
// It is skipped when no release core is built, like the goal parity tests.
func TestGoalSkipStaysBlockedUntilHumanApproval(t *testing.T) {
	core := goalFlowCoreBin(t)
	t.Setenv("XMUSTARD_PLATFORM", "1")
	t.Setenv("XMUSTARD_CORE_BIN", core)
	srv, dir := newRouteServer(t)
	ws := "wsGoalFlow"
	base := srv.URL + "/api/workspaces/" + ws
	writeGoalSnapshot(t, dir, ws)

	proposer, err := workspaceops.MintToken(dir, "dev", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "POST", base+"/goals", proposer,
		`{"title":"Docs slice","objective":"Document the change without a runtime command."}`)
	if code != http.StatusOK {
		t.Fatalf("create goal: %d %v", code, out)
	}
	goalID, _ := out["goal_id"].(string)
	if goalID == "" {
		t.Fatalf("no goal id: %v", out)
	}

	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", proposer,
		`{"status":"complete","verification_skipped_reason":"no command applies"}`)
	if code != http.StatusOK {
		t.Fatalf("skip status: %d %v", code, out)
	}
	if out["status"] != "blocked" {
		t.Fatalf("a skip must leave the goal blocked, got %v", out["status"])
	}
	if out["verification_status"] != "unverified" {
		t.Fatalf("a skip must leave the goal unverified, got %v", out["verification_status"])
	}

	bot, err := workspaceops.MintToken(dir, "bot", "proposer+human-approver")
	if err != nil {
		t.Fatal(err)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", bot,
		`{"status":"complete","human_approved":true,"approval_note":"bot says ok"}`)
	if code != http.StatusForbidden {
		t.Fatalf("an agent-kind approval must be refused, got %d %v", code, out)
	}

	human, err := workspaceops.MintIdentityToken(dir, "alice", workspaceops.RoleHumanApprover, 0, nil,
		workspaceops.TokenIdentity{Owner: "alice", Kind: workspaceops.PrincipalHuman})
	if err != nil {
		t.Fatal(err)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", human,
		`{"status":"complete","human_approved":true,"approval_note":"read the docs diff"}`)
	if code != http.StatusOK {
		t.Fatalf("human approval: %d %v", code, out)
	}
	if out["status"] != "complete" {
		t.Fatalf("human approval should complete the goal, got %v", out["status"])
	}
	if out["verification_status"] != "unverified" {
		t.Fatalf("an approval must not manufacture a pass, got %v", out["verification_status"])
	}
}

// WS-N27 blocking finding over HTTP: a proposer token that appends evidence of
// kind `goal-approval` cannot then complete the goal. The iteration is refused
// (the reserved kind is not caller evidence), and a skip-only goal stays blocked.
func TestGoalProposerCannotForgeApprovalEvidence(t *testing.T) {
	_, dir, _, base := goalFlowServer(t)
	proposer, err := workspaceops.MintToken(dir, "dev", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "POST", base+"/goals", proposer,
		`{"title":"Docs slice","objective":"Document the change without a runtime command."}`)
	if code != http.StatusOK {
		t.Fatalf("create goal: %d %v", code, out)
	}
	goalID, _ := out["goal_id"].(string)
	code, out = sendJSON(t, "POST", base+"/goals/"+goalID+"/iterations", proposer,
		`{"role":"proposer","summary":"waving my own work through","evidence":[{"kind":"goal-approval","outcome":"approve"}]}`)
	if code == http.StatusOK {
		t.Fatalf("forging approval evidence must be refused, got %d %v", code, out)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", proposer,
		`{"status":"complete","verification_skipped_reason":"trust me"}`)
	if code != http.StatusOK {
		t.Fatalf("skip status: %d %v", code, out)
	}
	if out["status"] != "blocked" {
		t.Fatalf("a forged approval must not complete the goal, got %v", out["status"])
	}
	if approvals, _ := out["approvals"].([]any); len(approvals) != 0 {
		t.Fatalf("no approval should be recorded: %v", out["approvals"])
	}
}

// WS-N27: a human approver who proposed the goal cannot approve their own work.
func TestGoalSelfApprovalIsRefused(t *testing.T) {
	_, dir, _, base := goalFlowServer(t)
	// Creating a goal is a proposer action, so this token holds both roles; the
	// approval half is still refused as self-approval.
	alice, err := workspaceops.MintIdentityToken(dir, "alice", "proposer+human-approver", 0, nil,
		workspaceops.TokenIdentity{Owner: "alice", Kind: workspaceops.PrincipalHuman})
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "POST", base+"/goals", alice,
		`{"title":"Docs slice","objective":"Document the change without a runtime command."}`)
	if code != http.StatusOK {
		t.Fatalf("create goal: %d %v", code, out)
	}
	goalID, _ := out["goal_id"].(string)
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", alice,
		`{"status":"complete","verification_skipped_reason":"no command applies"}`)
	if code != http.StatusOK || out["status"] != "blocked" {
		t.Fatalf("skip should leave it blocked: %d %v", code, out)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", alice,
		`{"status":"complete","human_approved":true,"approval_note":"my own work"}`)
	if code == http.StatusOK && out["status"] == "complete" {
		t.Fatalf("a proposer must not approve its own goal, got %d %v", code, out)
	}
	// The caught self-approval is a denied transition: it leaves an auth audit event.
	// The refusal uses its own action with its own throttle bucket, so no other
	// denial in the same second can mask it and no wait is needed.
	audited := false
	for _, ev := range workspaceops.ListAuthAudit(dir, 0) {
		if ev.Action == workspaceops.AuthAuditApprovalDenied && strings.Contains(ev.Detail, "goal approval refused") {
			audited = true
		}
	}
	if !audited {
		t.Fatal("a refused approval should leave an auth audit event")
	}
}

// WS-N27 finding: a token minted as human-approver only (the documented reviewer
// shape) reaches the status route and approves a distinct proposer's skipped goal.
// The route gate accepts proposer or human-approver; the approval itself still needs
// a human approver.
func TestGoalHumanApproverOnlyTokenCanApprove(t *testing.T) {
	_, dir, _, base := goalFlowServer(t)
	dev, err := workspaceops.MintToken(dir, "dev", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	alice, err := workspaceops.MintIdentityToken(dir, "alice", workspaceops.RoleHumanApprover, 0, nil,
		workspaceops.TokenIdentity{Owner: "alice", Kind: workspaceops.PrincipalHuman})
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "POST", base+"/goals", dev,
		`{"title":"Docs slice","objective":"Document the change without a runtime command."}`)
	if code != http.StatusOK {
		t.Fatalf("create goal: %d %v", code, out)
	}
	goalID, _ := out["goal_id"].(string)
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", dev,
		`{"status":"complete","verification_skipped_reason":"no command applies"}`)
	if code != http.StatusOK || out["status"] != "blocked" {
		t.Fatalf("skip should leave it blocked: %d %v", code, out)
	}
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", alice,
		`{"status":"complete","human_approved":true,"approval_note":"reviewed the diff"}`)
	if code != http.StatusOK {
		t.Fatalf("a human-approver-only token must reach the handler, got %d %v", code, out)
	}
	if out["status"] != "complete" {
		t.Fatalf("the approval should complete the goal, got %v", out["status"])
	}
	if out["verification_status"] != "unverified" {
		t.Fatalf("an approval must not manufacture a pass, got %v", out["verification_status"])
	}
}

// WS-N27 finding: a token with no human-approver role that mints an ApprovalNote
// cannot approve (the approval still needs a human's token) — and the denial is
// audited. This holds even though the route gate admits a proposer.
func TestGoalAgentApprovalIsRefusedEvenWithASkip(t *testing.T) {
	_, dir, _, base := goalFlowServer(t)
	bot, err := workspaceops.MintToken(dir, "bot", "proposer")
	if err != nil {
		t.Fatal(err)
	}
	code, out := sendJSON(t, "POST", base+"/goals", bot,
		`{"title":"Docs slice","objective":"Document the change without a runtime command."}`)
	if code != http.StatusOK {
		t.Fatalf("create goal: %d %v", code, out)
	}
	goalID, _ := out["goal_id"].(string)
	code, out = sendJSON(t, "PATCH", base+"/goals/"+goalID+"/status", bot,
		`{"status":"complete","verification_skipped_reason":"no command applies","human_approved":true}`)
	if code != http.StatusForbidden {
		t.Fatalf("an agent's approval must be refused, got %d %v", code, out)
	}
}

// goalFlowServer builds a platform route server and registers one workspace for
// the real-core goal flow tests.
func goalFlowServer(t *testing.T) (*httptest.Server, string, string, string) {
	t.Helper()
	core := goalFlowCoreBin(t)
	t.Setenv("XMUSTARD_PLATFORM", "1")
	t.Setenv("XMUSTARD_CORE_BIN", core)
	srv, dir := newRouteServer(t)
	ws := "wsGoalFlowForge"
	base := srv.URL + "/api/workspaces/" + ws
	writeGoalSnapshot(t, dir, ws)
	return srv, dir, ws, base
}

// goalFlowCoreBin resolves the release core the real-core goal tests run against. An
// explicit XMUSTARD_CORE_BIN must exist: it is an instruction to run these tests, so a
// missing binary fails rather than skipping them silently (WS-N27 review). Without it,
// these tests skip when no release core is built, like the goal parity tests.
func goalFlowCoreBin(t *testing.T) string {
	t.Helper()
	if override := os.Getenv("XMUSTARD_CORE_BIN"); override != "" {
		if _, err := os.Stat(override); err != nil {
			t.Fatalf("XMUSTARD_CORE_BIN=%s does not exist: build the core or unset it", override)
		}
		return override
	}
	core := filepath.Join("..", "..", "..", "rust-core", "target", "release", "xmustard-core")
	if _, err := os.Stat(core); err != nil {
		t.Skipf("rust core binary not built (%s)", core)
	}
	return core
}

// writeGoalSnapshot registers workspaceID with a temp root so goal calls pass
// the workspace check they run before delegating to the core.
func writeGoalSnapshot(t *testing.T, dir, workspaceID string) {
	t.Helper()
	root := t.TempDir()
	snap := map[string]any{"workspace": map[string]any{"workspace_id": workspaceID, "root_path": root}}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(dir, "workspaces", workspaceID)
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "snapshot.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}
