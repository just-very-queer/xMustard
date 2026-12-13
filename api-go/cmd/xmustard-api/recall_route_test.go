package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/workspaceops"
)

// newRouteServer serves the real route table (plus auth middleware) over a temp data dir.
func newRouteServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XMUSTARD_DATA_DIR", dir)
	srv := httptest.NewServer(bodyLimitMiddleware(authMiddleware(serverConfig{authMode: "auto", dataDir: dir}, newAPIHandler())))
	t.Cleanup(srv.Close)
	// runs before the env and temp dir above are restored and removed
	t.Cleanup(func() { waitRegistrationBaselines(t) })
	return srv, dir
}

// seedRecallWorkspace promotes n single-agent memories in a workspace with a real
// repo root; entry i mentions "topic<i>" and the last one references hot.go.
func seedRecallWorkspace(t *testing.T, dir, ws string, n int) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hot.go"), []byte("package hot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": root}}
	b, _ := json.Marshal(snap)
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspaces", ws, "snapshot.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	off := false
	settings, _ := json.Marshal(map[string]any{"require_multi_agent_verification": off})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		req := workspaceops.ProposeContextRequest{
			Title: fmt.Sprintf("fact %d", i), Content: fmt.Sprintf("topic%d detail", i), Source: "solo",
		}
		if i == n-1 {
			req.Paths = []string{"hot.go"}
		}
		if _, err := workspaceops.ProposeContext(dir, ws, req); err != nil {
			t.Fatal(err)
		}
	}
}

func getJSON(t *testing.T, url, token string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func entryCount(m map[string]any) int {
	list, _ := m["entries"].([]any)
	return len(list)
}

// Audit Go #1: plain `recall` (GET /context/active with no query/paths) must use the
// bounded ranked path, not dump every promoted entry.
func TestRecallRouteNoArgumentIsBounded(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsBig", 40)

	code, body := getJSON(t, srv.URL+"/api/workspaces/wsBig/context/active", "")
	if code != 200 {
		t.Fatalf("status %d: %v", code, body)
	}
	if n := entryCount(body); n != 8 {
		t.Fatalf("plain recall returned %d entries of 40; want bounded top-8", n)
	}
	if body["total_active"] != float64(40) || body["bounded"] != true {
		t.Fatalf("expected total_active=40 bounded=true, got total_active=%v bounded=%v", body["total_active"], body["bounded"])
	}
	if dc, _ := body["drift_checked"].(float64); dc > 32 {
		t.Fatalf("drift check not bounded: %v", dc)
	}
}

func TestRecallRouteEmptyQueriedAndPathFiltered(t *testing.T) {
	srv, dir := newRouteServer(t)

	code, body := getJSON(t, srv.URL+"/api/workspaces/wsEmpty/context/active", "")
	if code != 200 || entryCount(body) != 0 {
		t.Fatalf("empty workspace recall: %d %v", code, body)
	}

	seedRecallWorkspace(t, dir, "wsQ", 20)
	_, q := getJSON(t, srv.URL+"/api/workspaces/wsQ/context/active?query=topic7", "")
	list := q["entries"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["content"] != "topic7 detail" {
		t.Fatalf("queried recall: %v", q)
	}
	_, p := getJSON(t, srv.URL+"/api/workspaces/wsQ/context/active?paths=hot.go", "")
	list = p["entries"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["content"] != "topic19 detail" {
		t.Fatalf("path-filtered recall: %v", p)
	}
}

// WS-N9: a typed filter narrows a real recall through the route, and an unsupported
// operator is a 400 rather than an unfiltered answer. The filter travels as a repeatable
// query parameter and is validated before any storage work.
func TestRecallTypedFiltersOverHTTP(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsFilter", 3)
	// tag the middle memory so a filter has something to keep and something to drop
	if err := func() error {
		e, err := workspaceops.ProposeContext(dir, "wsFilter", workspaceops.ProposeContextRequest{
			Content: "tagged fact", Kind: "decision", Tags: []string{"security"}})
		_ = e
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	base := srv.URL + "/api/workspaces/wsFilter/context/active?query=f"

	code, body := getJSON(t, base+"&filter=kind:eq:decision", "")
	if code != 200 {
		t.Fatalf("kind:eq:decision: %d %v", code, body)
	}
	if n := entryCount(body); n != 1 {
		t.Fatalf("kind:eq:decision returned %d entries, want the one decision: %v", n, body)
	}
	if _, body = getJSON(t, base+"&filter=kind:ne:decision", ""); entryCount(body) != 3 {
		t.Fatalf("kind:ne:decision returned %d, want the three non-decisions", entryCount(body))
	}
	if _, body = getJSON(t, base+"&filter=tag:in:security,perf", ""); entryCount(body) != 1 {
		t.Fatalf("tag:in:security,perf returned %d, want the tagged one", entryCount(body))
	}
	for _, raw := range []string{"kind:gt:decision", "mood:eq:happy", "kind:eq", "kind:eq:a,b", "tier:eq:hot"} {
		code, body := getJSON(t, base+"&filter="+neturl.QueryEscape(raw), "")
		if code != http.StatusBadRequest || body["error"] == nil {
			t.Fatalf("filter=%q: want a structured 400, got %d %v", raw, code, body)
		}
	}
}

// A `filter=` pair that url.Values cannot parse must not be dropped into an unfiltered
// answer (WS-N9): a bad %-escape or a ';' inside the pair is exactly the shape the drop
// hides, so the ranked route parses strictly whenever the raw query names a filter and
// answers a structured 400. The raw strings are sent as written: Encode cannot produce a
// bare '%' or an unescaped ';'.
func TestRecallRefusesAMalformedFilterQueryString(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsBadFilter", 3)
	base := srv.URL + "/api/workspaces/wsBadFilter/context/active?query=f"
	for _, raw := range []string{
		"&filter=kind:eq:decision%",      // bad %-escape: the pair is unparseable
		"&filter=tag:in:x;y",             // ';' splits the pair, which url.Values drops
		"&filter=kind:eq:decision&x=%zz", // any unparseable pair alongside a filter
	} {
		code, body := getJSON(t, base+raw, "")
		if code != http.StatusBadRequest || body["error"] == nil {
			t.Fatalf("%s: want a structured 400, got %d %v", raw, code, body)
		}
		if entryCount(body) != 0 {
			t.Fatalf("%s: a refused filter answered %d entries", raw, entryCount(body))
		}
	}
	// the control: a legacy recall that names no filter keeps the tolerant parse, so an
	// unrelated ';' pair does not break a request that never asked to be filtered
	if code, body := getJSON(t, base+"&x=1;2", ""); code != http.StatusOK {
		t.Fatalf("a query with no filter must stay tolerant: %d %v", code, body)
	}
}

// The full promoted history remains available only as an explicit administrative read.
func TestRecallRouteFullHistoryIsAdministrative(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsAdmin", 30)
	admin, err := workspaceops.MintToken(dir, "root", "admin")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := workspaceops.MintToken(dir, "worker", "agent")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := getJSON(t, srv.URL+"/api/workspaces/wsAdmin/context/active?scope=all", agent); code != http.StatusForbidden {
		t.Fatalf("agent full-history read: want 403, got %d", code)
	}
	code, body := getJSON(t, srv.URL+"/api/workspaces/wsAdmin/context/active?scope=all", admin)
	if code != 200 || entryCount(body) != 30 {
		t.Fatalf("admin full-history read: %d entries=%d", code, entryCount(body))
	}
	code, body = getJSON(t, srv.URL+"/api/workspaces/wsAdmin/context/active", agent)
	if code != 200 || entryCount(body) != 8 {
		t.Fatalf("agent plain recall: %d entries=%d", code, entryCount(body))
	}
}

// Fable review #2: the sibling list route exposed the complete history (every filter,
// including the default) to non-admin principals, bypassing the bounded recall.
func TestContextListRouteIsAdministrative(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsList", 12)
	admin, _ := workspaceops.MintToken(dir, "root", "admin")
	agent, _ := workspaceops.MintToken(dir, "worker", "agent")
	reader, _ := workspaceops.MintToken(dir, "viewer", "readonly")
	for _, filter := range []string{"", "all", "promoted", "active", "verified", "pending", "rejected"} {
		for _, tok := range []string{agent, reader} {
			if code, _ := getJSON(t, srv.URL+"/api/workspaces/wsList/context?filter="+filter, tok); code != http.StatusForbidden {
				t.Fatalf("non-admin GET /context?filter=%q: want 403, got %d", filter, code)
			}
		}
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/workspaces/wsList/context?filter=promoted", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var list []any
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(list) != 12 {
		t.Fatalf("admin list: %d entries=%d", resp.StatusCode, len(list))
	}
	// POST remember stays an agent action.
	preq, _ := http.NewRequest("POST", srv.URL+"/api/workspaces/wsList/context", strings.NewReader(`{"content":"new fact"}`))
	preq.Header.Set("Authorization", "Bearer "+agent)
	presp, err := http.DefaultClient.Do(preq)
	if err != nil {
		t.Fatal(err)
	}
	presp.Body.Close()
	if presp.StatusCode != 200 {
		t.Fatalf("agent remember: %d", presp.StatusCode)
	}
}

// Fable review #3: an excessive limit is clamped to the maximum, not silently reset.
func TestRecallRouteClampsExcessiveLimit(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsClamp", 60)
	_, body := getJSON(t, srv.URL+"/api/workspaces/wsClamp/context/active?limit=500", "")
	if n := entryCount(body); n != maxRecallLimit || body["limit"] != float64(maxRecallLimit) {
		t.Fatalf("limit=500 returned %d entries (limit=%v); want clamp to %d", n, body["limit"], maxRecallLimit)
	}
}

// WS-N7 over the real route: the setting, the trusted run-key principal and the wire
// session_id combine through authentication and the HTTP handler, not only through
// RecallWith called with a hand-set Caller. The second recall from one session is the
// first that can carry echo_discount, because the first only records its query.
func TestRecallEchoDiscountOverHTTP(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsEchoHTTP", 1)
	on := true
	settings, _ := json.Marshal(map[string]any{
		"require_multi_agent_verification": false,
		"recall_echo_discount":             on,
		"trusted_run_key_principals":       []string{"alice"},
	})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	alice, err := workspaceops.MintToken(dir, "alice", "agent")
	if err != nil {
		t.Fatal(err)
	}
	base := srv.URL + "/api/workspaces/wsEchoHTTP"
	// "cache" and "invalidation" are separate scored terms; one entry matches both, so a
	// query for the second after the first carries an echo when the session is trusted.
	remember := func(content string) string {
		t.Helper()
		code, out := sendJSON(t, "POST", base+"/context", alice, `{"content":"`+content+`"}`)
		if code != http.StatusOK {
			t.Fatalf("remember %q: %d %v", content, code, out)
		}
		return out["id"].(string)
	}
	both := remember("the cache invalidation runs on write")
	get := func(who, query string) map[string]any {
		t.Helper()
		code, out := sendJSON(t, "GET", base+"/context/active?explain=true&render=compact&session_id=wire-session&query="+query, who, "")
		if code != http.StatusOK {
			t.Fatalf("recall %q: %d %v", query, code, out)
		}
		return out
	}
	if got := echoDiscounts(get(alice, "cache")); len(got) != 0 {
		t.Fatalf("the first recall of a session discounted: %v", got)
	}
	if got := scoreOfHTTP(t, get(alice, "invalidation"), both); got == nil {
		t.Fatal("the both-term entry was not returned")
	}
	got := get(alice, "invalidation")
	if d := scoreOfHTTP(t, got, both); d == nil || d["echo_discount"] == nil {
		t.Fatalf("the setting plus trusted principal plus session did not discount: %v", got)
	}
	// an untrusted principal naming the same session never sees a discount
	bob, err := workspaceops.MintToken(dir, "bob", "agent")
	if err != nil {
		t.Fatal(err)
	}
	if got := echoDiscounts(get(bob, "cache")); len(got) != 0 {
		t.Fatalf("an untrusted caller's first recall discounted: %v", got)
	}
	if got := echoDiscounts(get(bob, "invalidation")); len(got) != 0 {
		t.Fatalf("an untrusted caller's session discounted: %v", got)
	}
}

// scoreOfHTTP returns one compact entry's score_details by id, or nil.
func scoreOfHTTP(t *testing.T, res map[string]any, id string) map[string]any {
	t.Helper()
	entries, _ := res["entries"].([]any)
	for _, e := range entries {
		m, _ := e.(map[string]any)
		if m["id"] == id {
			d, _ := m["score_details"].(map[string]any)
			return d
		}
	}
	return nil
}

// echoDiscounts lists the nonzero score_details.echo_discount values of a compact recall.
func echoDiscounts(res map[string]any) []float64 {
	var out []float64
	entries, _ := res["entries"].([]any)
	for _, e := range entries {
		m, _ := e.(map[string]any)
		d, _ := m["score_details"].(map[string]any)
		if v, ok := d["echo_discount"].(float64); ok && v != 0 {
			out = append(out, v)
		}
	}
	return out
}

// WS-N24 over the real route: a recall whose transport names a session appends one
// metadata-only observability row, keyed by the authenticated principal and that
// session; a read with no transport session (plain HTTP) records none, and the response
// is unchanged either way.
func TestRecallRouteRecordsOneObservabilityRow(t *testing.T) {
	srv, dir := newRouteServer(t)
	seedRecallWorkspace(t, dir, "wsRecallLedger", 3)
	alice, err := workspaceops.MintToken(dir, "alice", "agent")
	if err != nil {
		t.Fatal(err)
	}
	base := srv.URL + "/api/workspaces/wsRecallLedger/context/active"
	// plain HTTP (no transport session header): answered as before, nothing recorded
	code, plain := sendJSON(t, "GET", base+"?query=detail", alice, "")
	if code != http.StatusOK || entryCount(plain) == 0 {
		t.Fatalf("recall without a transport session: %d %v", code, plain)
	}
	if rows, err := workspaceops.RecallEvents(dir, "wsRecallLedger", "", 10); err != nil || len(rows) != 0 {
		t.Fatalf("a sessionless recall recorded %d row(s): %v", len(rows), err)
	}
	// an MCP call names its session: one row, naming exactly what was delivered
	req, _ := http.NewRequest("GET", base+"?query=detail", nil)
	req.Header.Set("Authorization", "Bearer "+alice)
	req.Header.Set("X-Xmustard-Session-Id", "mcp-route-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != 200 || entryCount(body) == 0 {
		t.Fatalf("session recall: %d %v", resp.StatusCode, body)
	}
	if !workspaceops.FlushSessionLedger(dir, 10*time.Second) {
		t.Fatal("the session ledger did not settle")
	}
	rows, err := workspaceops.RecallEvents(dir, "wsRecallLedger", "", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("recall rows %v %v", rows, err)
	}
	if rows[0].Tool != "recall" {
		t.Fatalf("row %+v", rows[0])
	}
	delivered := rows[0].Recall.Delivered
	if len(delivered) != entryCount(body) {
		t.Fatalf("row delivered %v, response returned %d", delivered, entryCount(body))
	}
	// every delivered id is the response's own id, and no content rides along
	for _, e := range body["entries"].([]any) {
		id := e.(map[string]any)["id"].(string)
		if !slices.Contains(delivered, id) {
			t.Fatalf("delivered %v lacks returned %s", delivered, id)
		}
	}
	// the row answered without the prompt: read it back by the session it named
	keys, err := workspaceops.RecallEvents(dir, "wsRecallLedger", "", 1)
	if err != nil || len(keys) != 1 {
		t.Fatalf("read back %v %v", keys, err)
	}
	byKey, err := workspaceops.RecallEvents(dir, "wsRecallLedger", keys[0].Session, 10)
	if err != nil || len(byKey) != 1 || len(byKey[0].Recall.Delivered) != len(delivered) {
		t.Fatalf("read by execution key %v %v", byKey, err)
	}
}

// WS-N24 over the real MCP tool path (not a hand-set header): a client calls `recall`
// through /mcp with evidence delivery, and the one recall row lands keyed to the
// connection's own transport session under the reserved recall client, so it never
// becomes a session in a list.
func TestMCPRecallToolRecordsOneObservabilityRow(t *testing.T) {
	srv, dir, tokens := mcpServer(t, exposurePosture{}, map[string]string{"alice": "agent"})
	// single-agent mode, so the seed promotes on its author's word and recall returns it
	off := false
	settings, _ := json.Marshal(map[string]any{"require_multi_agent_verification": off})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := workspaceops.MintToken(dir, "seed", "agent")
	if err != nil {
		t.Fatal(err)
	}
	if code, out := sendJSON(t, http.MethodPost, srv.URL+"/api/workspaces/ws/context", created, `{"content":"release process notes"}`); code != http.StatusOK {
		t.Fatalf("seed: %d %v", code, out)
	}
	c := &mcpHTTPClient{t: t, url: srv.URL + "/mcp?workspace=ws", token: tokens["alice"]}
	c.initialize()
	res := c.call(2, "recall", map[string]any{"q": "release"})
	if res["isError"] == true {
		t.Fatalf("recall: %v", res)
	}
	if !workspaceops.FlushSessionLedger(dir, 10*time.Second) {
		t.Fatal("the session ledger did not settle")
	}
	rows, err := workspaceops.RecallEvents(dir, "ws", "", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("recall rows %v %v", rows, err)
	}
	// the row's session is the transport's own (what Evidence.SessionID assigned), under
	// the reserved recall client, so it is a ledger anchor and never a listed session
	if !strings.HasPrefix(rows[0].Session, "recall:") {
		t.Fatalf("the row named session %q, want the reserved recall client", rows[0].Session)
	}
	// the delivered ids are the tool result's own, so the row answers the call
	if len(rows[0].Recall.Delivered) == 0 || !strings.Contains(resultText(res), rows[0].Recall.Delivered[0]) {
		t.Fatalf("row delivered %v, result %q", rows[0].Recall.Delivered, resultText(res))
	}
}

// include_shared over the real route (WS-30e): the query parameter turns a recall into
// a cross-workspace read, the caller is the authenticated principal (never a query
// field), and a foreign memory is served only after a grant and a verified_here
// applicability admit it. A read that names no principal is refused, not silently
// narrowed to the default workspace store.
func TestRecallIncludeSharedOverHTTP(t *testing.T) {
	srv, dir := newRouteServer(t)
	off := false
	settings, _ := json.Marshal(map[string]any{"require_multi_agent_verification": off})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	alice, err := workspaceops.MintToken(dir, "alice", "agent")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := workspaceops.MintToken(dir, "root", "admin")
	if err != nil {
		t.Fatal(err)
	}
	// ws-2 holds alice's global memory; ws-1 is where it is read
	_, mine := sendJSON(t, "POST", srv.URL+"/api/workspaces/ws-2/context", alice,
		`{"content":"the home image pins the toolchain omega","visibility":"global"}`)
	id, _ := mine["id"].(string)
	if id == "" {
		t.Fatalf("remember global: %v", mine)
	}

	// without the grant, include_shared serves nothing foreign, and a plain recall did
	// not serve it either
	if body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-1/context/active?query=home+image+omega", alice); slices.Contains(entryIDs(body), id) {
		t.Fatalf("a plain recall served the foreign memory: %v", body)
	}
	if body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-1/context/active?query=home+image+omega&include_shared=true", alice); slices.Contains(entryIDs(body), id) {
		t.Fatalf("include_shared without a grant served the foreign memory: %v", body)
	}

	// the operator shares the memory INTO ws-1: the path workspace is the target, the
	// memory's own workspace is the source, and the entry is marked verified here
	code, out := sendJSON(t, "POST", srv.URL+"/api/workspaces/ws-1/context/shares", admin,
		`{"entry_id":"`+id+`","grant":true,"state":"verified_here"}`)
	if code != http.StatusOK {
		t.Fatalf("grant: %d %v", code, out)
	}

	body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-1/context/active?query=home+image+omega&include_shared=true", alice)
	entry := entryByID(body, id)
	if entry == nil {
		t.Fatalf("a granted, verified global memory was not served: %v", body)
	}
	if entry["source_workspace"] != "ws-2" || entry["applicability"] != "verified_here" {
		t.Fatalf("the foreign entry is not labelled with its source and standing: %v", entry)
	}

	// a SECOND principal in the same workspace is not served another principal's shared
	// memory, even in the workspace it was shared into: the read is the caller's own
	bob, err := workspaceops.MintToken(dir, "bob", "agent")
	if err != nil {
		t.Fatal(err)
	}
	if body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-1/context/active?query=home+image+omega&include_shared=true", bob); slices.Contains(entryIDs(body), id) {
		t.Fatalf("another principal was served alice's shared memory: %v", body)
	}

	// the grant and the standing survive, but the memory is retracted at home: the
	// rank-state filter applies to the foreign arm too, so it is not served under the
	// default promoted view (round 3: the unparenthesised OR let it through)
	if code, out := sendJSON(t, "DELETE", srv.URL+"/api/workspaces/ws-2/context/"+id, admin,
		`{"reason":"wrong"}`); code != http.StatusOK {
		t.Fatalf("retract: %d %v", code, out)
	}
	if body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-1/context/active?query=home+image+omega&include_shared=true", alice); slices.Contains(entryIDs(body), id) {
		t.Fatalf("a retracted foreign memory was served under the default status: %v", body)
	}
}

// A share's target is the route's path workspace, never a body field: a body
// target_workspace is ignored by decoding, so a caller cannot redirect a share to a
// store the path does not name. The source workspace is not a field at all.
func TestShareIgnoresABodyTarget(t *testing.T) {
	srv, dir := newRouteServer(t)
	off := false
	settings, _ := json.Marshal(map[string]any{"require_multi_agent_verification": off})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	alice, _ := workspaceops.MintToken(dir, "alice", "agent")
	admin, _ := workspaceops.MintToken(dir, "root", "admin")
	_, mine := sendJSON(t, "POST", srv.URL+"/api/workspaces/ws-2/context", alice,
		`{"content":"the home image pins the toolchain omega","visibility":"global"}`)
	id, _ := mine["id"].(string)
	if id == "" {
		t.Fatalf("remember global: %v", mine)
	}
	// the path names ws-1 (the target); the body tries to name ws-3 — it is ignored, so
	// the grant is ws-2 -> ws-1 and a ws-3 read sees nothing
	code, out := sendJSON(t, "POST", srv.URL+"/api/workspaces/ws-1/context/shares", admin,
		`{"target_workspace":"ws-3","entry_id":"`+id+`","grant":true,"state":"verified_here"}`)
	if code != http.StatusOK {
		t.Fatalf("share: %d %v", code, out)
	}
	if out["grant"].(map[string]any)["target_workspace"] != "ws-1" {
		t.Fatalf("a body target_workspace steered the share away from the path: %v", out)
	}
	if body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-1/context/active?query=home+image+omega&include_shared=true", alice); !slices.Contains(entryIDs(body), id) {
		t.Fatalf("the share did not land on the path's target ws-1: %v", body)
	}
	if body := getJSONStatus(t, srv.URL+"/api/workspaces/ws-3/context/active?query=home+image+omega&include_shared=true", alice); slices.Contains(entryIDs(body), id) {
		t.Fatalf("the body's target ws-3 was granted: %v", body)
	}
}

// The share route's refusals over the real route: it is an operator (admin) route, and
// it writes only for a global memory in ANOTHER workspace. Every refusal is a 4xx with
// no grant written, so a non-admin, a workspace-scoped memory and a same-workspace
// memory cannot be shared by any caller.
func TestShareRouteRefusals(t *testing.T) {
	srv, dir := newRouteServer(t)
	off := false
	settings, _ := json.Marshal(map[string]any{"require_multi_agent_verification": off})
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	alice, _ := workspaceops.MintToken(dir, "alice", "agent")
	admin, _ := workspaceops.MintToken(dir, "root", "admin")
	base := srv.URL + "/api/workspaces"
	_, g := sendJSON(t, "POST", base+"/ws-2/context", alice,
		`{"content":"the home image pins the toolchain omega","visibility":"global"}`)
	globalID, _ := g["id"].(string)
	_, w := sendJSON(t, "POST", base+"/ws-2/context", alice, `{"content":"a workspace-scoped note"}`)
	wsID, _ := w["id"].(string)

	// non-admin: 403 before the body is read
	if code, body := sendJSON(t, "POST", base+"/ws-1/context/shares", alice,
		`{"entry_id":"`+globalID+`","grant":true}`); code != http.StatusForbidden {
		t.Fatalf("agent share: want 403, got %d %v", code, body)
	}
	// a workspace-scoped memory cannot be shared
	if code, body := sendJSON(t, "POST", base+"/ws-1/context/shares", admin,
		`{"entry_id":"`+wsID+`","grant":true}`); code != http.StatusForbidden {
		t.Fatalf("workspace-scoped share: want 403, got %d %v", code, body)
	}
	// a memory already in the target workspace cannot be shared into it
	if code, body := sendJSON(t, "POST", base+"/ws-2/context/shares", admin,
		`{"entry_id":"`+globalID+`","grant":true}`); code != http.StatusForbidden {
		t.Fatalf("same-workspace share: want 403, got %d %v", code, body)
	}
	// the refusals wrote nothing: ws-1 has no grant for the memory
	if body := getJSONStatus(t, base+"/ws-1/context/active?query=home+image+omega&include_shared=true", alice); slices.Contains(entryIDs(body), globalID) {
		t.Fatalf("a refused share still granted the memory: %v", body)
	}
}

// The share route is a mutating route: read-only mode refuses it with 403 read_only, so
// an operator cannot record a share into a data dir that is meant to take no writes.
func TestShareRouteRefusedInReadOnlyMode(t *testing.T) {
	srv, dir := securityServer(t, exposurePosture{ReadOnly: true})
	admin := mint(t, dir, "rootRO", "admin")
	code, body := call(t, "POST", srv.URL+"/api/workspaces/ws-1/context/shares", admin,
		`{"entry_id":"ctx_x","grant":true}`, nil)
	if code != http.StatusForbidden || body["reason"] != "read_only" {
		t.Fatalf("share in read-only mode: want 403 read_only, got %d %v", code, body)
	}
}

func getJSONStatus(t *testing.T, url, token string) map[string]any {
	t.Helper()
	code, body := getJSON(t, url, token)
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %v", url, code, body)
	}
	return body
}

func entryIDs(body map[string]any) []string {
	list, _ := body["entries"].([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			if id, _ := m["id"].(string); id != "" {
				out = append(out, id)
			}
		}
	}
	return out
}

func entryByID(body map[string]any, id string) map[string]any {
	list, _ := body["entries"].([]any)
	for _, e := range list {
		if m, ok := e.(map[string]any); ok && m["id"] == id {
			return m
		}
	}
	return nil
}
