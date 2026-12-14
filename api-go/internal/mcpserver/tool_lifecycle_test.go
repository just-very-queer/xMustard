package mcpserver

import "testing"

// The WS-19A lifecycle and WS-19B provenance arguments reach the API in the shapes its handlers decode:
// integers as JSON numbers, lists as arrays, fetch-by-id on the recall route.
func TestLifecycleArgumentsBuild(t *testing.T) {
	cases := []struct {
		tool       *Tool
		args       map[string]string
		path, body string
	}{
		{rememberTool, map[string]string{"workspace_id": "w", "op": "edit", "entry_id": "e1", "base_revision": "3",
			"reason": "moved", "old_string": "a", "new_string": "b"},
			"/api/workspaces/w/context",
			`{"base_revision":3,"entry_id":"e1","new_string":"b","old_string":"a","op":"edit","reason":"moved"}`},
		{rememberTool, map[string]string{"workspace_id": "w", "content": "c", "supersedes": "e1,e2", "expires": "2026-12-31"},
			"/api/workspaces/w/context", `{"content":"c","expires":"2026-12-31","supersedes":["e1","e2"]}`},
		// WS-28: valid_from reaches the request body only when set (PAR-PROV-02)
		{rememberTool, map[string]string{"workspace_id": "w", "content": "c", "valid_from": "2026-01-01"},
			"/api/workspaces/w/context", `{"content":"c","valid_from":"2026-01-01"}`},
		{verifyTool, map[string]string{"workspace_id": "w", "entry_id": "e1", "outcome": "retract", "revision": "2"},
			"/api/workspaces/w/context/e1/verify?approve=true", `{"outcome":"retract","revision":2}`},
		// WS-19B provenance and evidence-bound votes
		{rememberTool, map[string]string{"workspace_id": "w", "content": "c", "evidence": "h1,h2", "run_id": "run_1"},
			"/api/workspaces/w/context", `{"content":"c","evidence":["h1","h2"],"run_id":"run_1"}`},
		{verifyTool, map[string]string{"workspace_id": "w", "entry_id": "e1", "outcome": "duplicate_of", "target": "e2",
			"evidence_handle": "h1"},
			"/api/workspaces/w/context/e1/verify?approve=true", `{"evidence_handle":"h1","outcome":"duplicate_of","target":"e2"}`},
		{recallTool, map[string]string{"workspace_id": "w", "entry_id": "e1", "history": "true"},
			"/api/workspaces/w/context/active?entry_id=e1&history=true", ""},
		// WS-27 claims and relations, and the recall claim and merge filters
		{rememberTool, map[string]string{"workspace_id": "w", "content": "c",
			"claims": " go | pinned_to | 1.22 ; api|requires|postgres;bad", "relations": "refines:e1, contradicts:e2"},
			"/api/workspaces/w/context", `{"claims":[{"object":"1.22","predicate":"pinned_to","subject":"go"},` +
				`{"object":"postgres","predicate":"requires","subject":"api"},{"object":"","predicate":"","subject":"bad"}],` +
				`"content":"c","relations":[{"kind":"refines","target":"e1"},{"kind":"contradicts","target":"e2"}]}`},
		{recallTool, map[string]string{"workspace_id": "w", "subject": "go", "predicate": "pinned_to", "include_merged": "true"},
			"/api/workspaces/w/context/active?include_merged=true&subject=go&predicate=pinned_to&max_chars=4000", ""},
		// WS-N22 same-principal idempotency: `idempotent` travels in the body only when set.
		{rememberTool, map[string]string{"workspace_id": "w", "content": "c", "idempotent": "true"},
			"/api/workspaces/w/context", `{"content":"c","idempotent":true}`},
		{rememberTool, map[string]string{"workspace_id": "w", "content": "c", "idempotent": "false"},
			"/api/workspaces/w/context", `{"content":"c"}`},
	}
	for _, c := range cases {
		_, path, body := c.tool.Build(c.args)
		if path != c.path || body != c.body {
			t.Errorf("%s: got %s %s, want %s %s", c.tool.Name, path, body, c.path, c.body)
		}
	}
}
