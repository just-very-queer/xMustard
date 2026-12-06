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
