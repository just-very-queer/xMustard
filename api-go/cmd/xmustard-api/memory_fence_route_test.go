package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/workspaceops"
)

// WS-N6 round 3: a workspace whose governance write lease is held by a process that
// cannot be proven gone answers a governed-memory write with the documented 409 and the
// intended publication text. No earlier test drove ErrFenceHeld through a route.
func TestStuckWriteLeaseAnswersRememberWith409(t *testing.T) {
	srv, dir := newRouteServer(t)
	root, err := workspaceops.MintToken(dir, "root", "admin")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := workspaceops.MintToken(dir, "writer", "agent")
	if err != nil {
		t.Fatal(err)
	}
	const ws = "wsStuckLease"
	// Take the lease as a process on another host: no acquirer here can prove it gone, so
	// every governance write is refused rather than stealing it.
	s, err := govstore.Open(context.Background(), filepath.Join(dir, "governance.db"), govstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.AcquireWriteFence(context.Background(), ws, govstore.FenceHolder{
		PID: 424242, Host: "gone-host", Machine: "another-installation", StartMarker: 1,
	}); err != nil {
		t.Fatalf("hold the lease: %v", err)
	}

	req, _ := http.NewRequest("POST", srv.URL+"/api/workspaces/"+ws+"/context",
		strings.NewReader(`{"content":"a memory under a stuck lease"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+agent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %v", resp.StatusCode, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "governance write lease") || !strings.Contains(msg, "lease-clear") {
		t.Fatalf("the 409 does not carry the intended text: %v", out)
	}
	// One mapping: the text is not the store's internal message, and not doubled.
	if strings.Contains(msg, "cannot take over write lease") || strings.Count(msg, "governance write lease") > 1 {
		t.Fatalf("the published 409 text is the internal or a doubled one: %q", msg)
	}
	// The write did not commit: a root can read the workspace and find nothing.
	if code, list := sendJSON(t, "GET", srv.URL+"/api/workspaces/"+ws+"/context", root, ""); code == http.StatusOK {
		if items, _ := list["entries"].([]any); len(items) != 0 {
			t.Fatalf("a refused write committed: %v", list)
		}
	}
}
