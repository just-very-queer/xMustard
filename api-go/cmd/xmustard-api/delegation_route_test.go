package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// WS-N13 at the HTTP layer: a delegate is minted through the admin API with an explicit
// delegated_by claim, resolves as a separate principal, and cannot approve its parent's
// proposal; an independent verifier completes the gate; and the parent's own direct
// approval rules are unchanged.

func TestDelegatedTokenOverHTTP(t *testing.T) {
	srv, dir := newRouteServer(t)
	tok := map[string]string{}
	for id, role := range map[string]string{"root": "admin", "author": "agent", "peer1": "agent", "peer2": "agent"} {
		raw, err := workspaceops.MintToken(dir, id, role)
		if err != nil {
			t.Fatal(err)
		}
		tok[id] = raw
	}
	call := func(who, method, path, body string, want int) (map[string]any, string) {
		t.Helper()
		code, out := sendJSON(t, method, srv.URL+path, tok[who], body)
		if code != want {
			t.Fatalf("%s %s as %s: want %d, got %d %v", method, path, who, want, code, out)
		}
		b, _ := json.Marshal(out)
		return out, string(b)
	}

	// the parent mints a delegate with an explicit capability scope
	minted, _ := call("root", "POST", "/api/auth/tokens",
		`{"id":"child","role":"proposer+verifier","delegated_by":"root","capabilities":["verifier","proposer"],`+
			`"owner":"root","kind":"agent"}`, http.StatusOK)
	tok["child"] = minted["token"].(string)
	// a delegate wider than the scope is refused, and so is a delegate of an unknown parent
	call("root", "POST", "/api/auth/tokens",
		`{"id":"greedy","role":"admin","delegated_by":"root","capabilities":["proposer"]}`, http.StatusBadRequest)
	call("root", "POST", "/api/auth/tokens",
		`{"id":"orphan","role":"proposer","delegated_by":"ghost","capabilities":["proposer"]}`, http.StatusBadRequest)
	// approval and operator capability are never delegable (WS-N13): a mint that tries to
	// hand them to a delegate is refused, so a delegate can never sign through HTTP or MCP
	for _, body := range []string{
		`{"id":"signer","role":"human-approver","kind":"human","delegated_by":"root","capabilities":["human-approver"]}`,
		`{"id":"operator","role":"admin","delegated_by":"root","capabilities":["admin"]}`,
	} {
		call("root", "POST", "/api/auth/tokens", body, http.StatusBadRequest)
	}

	// whoami names the delegation
	who, _ := call("child", "GET", "/api/auth/whoami", "", http.StatusOK)
	if who["delegated_by"] != "root" || who["id"] != "child" {
		t.Fatalf("whoami: %v", who)
	}

	// the delegate proposes; its own vote and its parent's vote are both refused (403)
	e, _ := call("child", "POST", "/api/workspaces/wsDelegation/context",
		`{"content":"the build uses make","permission":"readwrite"}`, http.StatusOK)
	id := e["id"].(string)
	call("child", "POST", "/api/workspaces/wsDelegation/context/"+id+"/verify?approve=true", "", http.StatusForbidden)
	call("root", "POST", "/api/workspaces/wsDelegation/context/"+id+"/verify?approve=true", "", http.StatusForbidden)
	// a delegate never holds approval authority on the HTTP surface either: the approver
	// lifecycle route refuses it, and it cannot be re-minted with the approver capability
	call("child", "DELETE", "/api/workspaces/wsDelegation/context/"+id+"?reason=r", "", http.StatusForbidden)

	// the refusal is audited: the per-workspace governance audit names the action and the
	// entry. wsDelegation is not a registered work tree, so ListAuditEvents (which loads
	// the snapshot) refuses it; read the append-only log the store writes instead.
	raw, err := os.ReadFile(filepath.Join(dir, "workspaces", "wsDelegation", "audit_log.json"))
	if err != nil {
		t.Fatalf("the audit log was not written: %v", err)
	}
	var events []struct {
		Action   string `json:"action"`
		TargetID string `json:"target_id"`
	}
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatal(err)
	}
	audited := 0
	for _, ev := range events {
		if ev.Action == workspaceops.AuditDelegationRefused && ev.TargetID == id {
			audited++
		}
	}
	if audited != 2 {
		t.Fatalf("the two refused delegations were audited %d times: %s", audited, raw)
	}

	// independent verifiers complete the gate, exactly as for an ordinary proposal
	call("peer1", "POST", "/api/workspaces/wsDelegation/context/"+id+"/verify?approve=true", "", http.StatusOK)
	if v, _ := call("peer2", "POST", "/api/workspaces/wsDelegation/context/"+id+"/verify?approve=true", "", http.StatusOK); v["promoted"] != true {
		t.Fatalf("independent verifiers did not promote: %v", v)
	}
}

// TestDelegationRefusedWhenRecordWidened: a hand-edited store can widen a delegate's role,
// but the auth middleware refuses the token rather than serve it with widened access, with
// reason delegation_refused and an auth-audit event. This is the only HTTP-level test of
// that branch; the resolution half is the unit test above.
func TestDelegationRefusedWhenRecordWidened(t *testing.T) {
	srv, dir := newRouteServer(t)
	admin, err := workspaceops.MintToken(dir, "root", "admin")
	if err != nil {
		t.Fatal(err)
	}
	// mint the delegate through the API so the store has a real record
	code, out := sendJSON(t, "POST", srv.URL+"/api/auth/tokens", admin,
		`{"id":"child","role":"proposer","delegated_by":"root","capabilities":["proposer"],"owner":"root"}`)
	if code != http.StatusOK {
		t.Fatalf("mint delegate: %d %v", code, out)
	}
	child := out["token"].(string)
	if code, _ := sendJSON(t, "GET", srv.URL+"/api/auth/whoami", child, ""); code != http.StatusOK {
		t.Fatalf("the delegate cannot read whoami before the edit: %d", code)
	}

	// hand-edit the stored record to admin and drop the cache so the server re-reads it
	path := filepath.Join(dir, "agent_tokens.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatal(err)
	}
	edited := false
	for _, r := range recs {
		if r["id"] == "child" {
			r["role"] = "admin"
			edited = true
		}
	}
	if !edited {
		t.Fatal("delegate record not found")
	}
	b, _ := json.Marshal(recs)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// the cache keys on inode, mtime and size, re-reading when the mtime moves (a write
	// here lands after the load, so it re-reads); a same-tick rewrite is covered by the
	// racy window. No cache handle is reachable from this package, so the write is all
	// the test needs.

	code, out = sendJSON(t, "GET", srv.URL+"/api/auth/whoami", child, "")
	if code != http.StatusForbidden || out["reason"] != "delegation_refused" {
		t.Fatalf("a widened delegate token was served: %d %v", code, out)
	}
	audited := false
	for _, ev := range workspaceops.ListAuthAudit(dir, 0) {
		if ev.Action == workspaceops.ActionDelegationRefused && ev.Actor == "child" {
			audited = true
		}
	}
	if !audited {
		t.Fatal("the refused delegation was not audited")
	}
}
