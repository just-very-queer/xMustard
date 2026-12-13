package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// `mode=text` is its own lane, not the hybrid under another name: the core is asked
// for the text mode, and the answer's hits are its own.
func TestSearchTextModeReachesTheCoreAsItsOwnLane(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	hits := `{"workspace_id":"ws","query":"retry","total":1,"hits":[` +
		`{"kind":"symbol","name":"retry","path":"a.go","line":1,"score":1,` +
		`"lanes_matched":["body"],"reason":"body: term in the chunk body"}]}`
	argsFile := dir + "/args"
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+hits+"\nEOF\n")
	// startAPIProc registers the kill-and-wait cleanup; a second Wait on the same cmd
	// blocks forever.
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?mode=text&lang=go&q=retry")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("mode=text: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var res struct {
		Total int `json:"total"`
		Hits  []struct {
			Path         string   `json:"path"`
			LanesMatched []string `json:"lanes_matched"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 || len(res.Hits) != 1 {
		t.Fatalf("mode=text must return the core's own hits, got %+v", res)
	}
	if len(res.Hits[0].LanesMatched) == 0 || res.Hits[0].LanesMatched[0] != "body" {
		t.Fatalf("a text hit names the body lane: %+v", res.Hits[0])
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := string(raw)
	for _, want := range []string{"--mode=text", "--lang=go"} {
		if !strings.Contains(args, want+"\n") {
			t.Fatalf("missing %q in core args %q", want, args)
		}
	}
}

func TestSearchIntentModeReachesTheCore(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	argsFile := dir + "/intent-args"
	reply := `{"workspace_id":"ws","query":"behavior","total":0,"hits":[],"degradations":["semantic_unavailable"]}`
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+reply+"\nEOF\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?mode=intent&q=behavior")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mode=intent: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "--mode=intent\n") {
		t.Fatalf("intent mode did not reach the core: %q", args)
	}
}

// `lang` keeps the ast-grep hint in pattern mode: it is passed on, and an unknown
// language is ast-grep's own refusal, not a silent empty answer.
func TestSearchLangKeepsThePatternModeHint(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	argsFile := dir + "/args"
	// pattern mode answers from the semantic materialization, which is a different
	// store; an unknown language is refused there, so the shape is asserted instead.
	pattern := `{"match_count":0,"truncated":false,"generated_at":"t"}`
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+pattern+"\nEOF\n")
	// startAPIProc registers the kill-and-wait cleanup; a second Wait on the same cmd
	// blocks forever.
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	q := url.Values{"mode": {"pattern"}, "lang": {"go"}, "q": {"$A && $A()"}}
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Language string `json:"language"`
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("mode=pattern: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	// The hint must reach ast-grep, not merely avoid the lexical --lang flag: an absent
	// language in the recorded result is ast-grep searching every language, which the old
	// assertion could not see.
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("mode=pattern body: %v (%s)", err, body)
	}
	if out.Language != "go" {
		t.Fatalf("pattern mode keeps lang as the ast-grep hint: got %q, want \"go\"", out.Language)
	}
	// the pattern lane never asked the core's `search`, so no --lang flag was sent.
	// Reading the args file only when it exists passes vacuously when the file was never
	// written, so the positive assertion above is what makes this one mean something.
	if raw, err := os.ReadFile(argsFile); err == nil && strings.Contains(string(raw), "--lang=") {
		t.Fatalf("pattern mode must not send --lang to the core: %q", raw)
	}
}

// `rerank` must not be a way around the two filters this row added. The rerank branch
// sits before the lexical default and calls a search that takes no `mode` or `lang`, so
// without a guard `mode=text&rerank=...` answers from the unfiltered hybrid: a path-only
// match, or a file in another language, in a response that says it was asked for neither.
func TestSearchRerankDoesNotBypassTheLexicalFilters(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	hybrid := `{"workspace_id":"ws","query":"retry","total":1,"hits":[` +
		`{"kind":"file","name":"notes","path":"a.md","line":null,"score":1,` +
		`"lanes_matched":["bm25"],"reason":"bm25: every query term in the chunk"}]}`
	core := writeScript(t, "cat <<'EOF'\n"+hybrid+"\nEOF\n")
	// startAPIProc registers the kill-and-wait cleanup; a second Wait on the same cmd
	// blocks forever.
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, tc := range []struct {
		name string
		q    url.Values
	}{
		{"text mode", url.Values{"mode": {"text"}, "q": {"retry"}, "rerank": {"just-mini"}}},
		{"lang filter", url.Values{"lang": {"go"}, "q": {"retry"}, "rerank": {"just-mini"}}},
	} {
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + tc.q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		// 400 is the fail-closed answer; 200 would hand back an unfiltered hybrid hit.
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("%s with rerank must not answer from the unfiltered hybrid: 200 %s",
				tc.name, body)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s with rerank: status %d, want 400", tc.name, resp.StatusCode)
		}
	}
}

// WS-N9: a named vector metric reaches the core as its own flag only when it is not the
// default, and an unknown one is a 400 before the core runs — never a silent cosine.
func TestSearchMetricIsValidatedAndForwarded(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	argsFile := dir + "/metric-args"
	hits := `{"workspace_id":"ws","query":"retry","total":0,"hits":[]}`
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+hits+"\nEOF\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, metric := range []string{"dot", "euclidean"} {
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?q=retry&metric=" + metric)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("metric=%s: status %d: %s", metric, resp.StatusCode, body)
		}
		raw, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "--metric="+metric+"\n") {
			t.Fatalf("metric=%s did not reach the core: %q", metric, raw)
		}
	}
	// the default metric is not sent: the core's own default is the cosine
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?q=retry&metric=cosine")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if raw, err := os.ReadFile(argsFile); err == nil && strings.Contains(string(raw), "--metric=") {
		t.Fatalf("the default metric must not be sent: %q", raw)
	}
	// an unknown metric is a 400, and the core never ran for it
	_ = os.Remove(argsFile)
	resp, err = testClient.Get(p.base + "/api/workspaces/ws/search?q=retry&metric=manhattan")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("metric=manhattan: status %d, want 400: %s", resp.StatusCode, body)
	}
	if _, err := os.Stat(argsFile); err == nil {
		t.Fatalf("an unknown metric still reached the core")
	}
	// A metric names how the FUZZY lane maps its score, so a mode with no fuzzy lane
	// (symbol, pattern, exact, regex) refuses it rather than accepting and ignoring it
	// (WS-N9). The core must never run for such a call.
	for _, mode := range []string{"text", "symbol", "pattern", "exact", "regex"} {
		_ = os.Remove(argsFile)
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?q=retry&mode=" + mode + "&metric=dot")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("mode=%s with metric=dot: status %d, want 400: %s", mode, resp.StatusCode, body)
		}
	}
	// the default cosine is a no-op under any mode and composes, including the ranked
	// ones the metric applies to
	resp, err = testClient.Get(p.base + "/api/workspaces/ws/search?q=retry&mode=exact&metric=cosine")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mode=exact with metric=cosine: status %d, want 200", resp.StatusCode)
	}
}

// A revision read has no fuzzy lane: the core answers rev= from its revision search and
// scan, which never read a metric. So a non-default metric with rev= is a 400 and the core
// never runs, under the default mode and under hybrid alike, rather than accepted and
// silently dropped. The default cosine is a no-op and still composes with rev=.
func TestSearchRefusesAMetricWithRev(t *testing.T) {
	dir := t.TempDir()
	revWorkspace(t, dir, "ws")
	argsFile := dir + "/rev-metric-args"
	hits := `{"workspace_id":"ws","rev":"HEAD","commit":"abc","total":0,"hits":[]}`
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+hits+"\nEOF\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, q := range []url.Values{
		{"q": {"retry"}, "rev": {"HEAD"}, "metric": {"dot"}},
		{"q": {"retry"}, "rev": {"HEAD"}, "metric": {"euclidean"}, "mode": {"hybrid"}},
		{"q": {"retry"}, "rev": {"HEAD"}, "metric": {"Dot"}},
	} {
		_ = os.Remove(argsFile)
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "rev= cannot be combined with metric=") {
			t.Fatalf("%v: status %d, want 400 naming the rev/metric refusal: %s", q, resp.StatusCode, body)
		}
		if _, err := os.Stat(argsFile); err == nil {
			t.Fatalf("%v: the core ran for a refused metric", q)
		}
	}
	// the default metric composes with rev=: the revision read runs and no metric is sent
	_ = os.Remove(argsFile)
	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?q=retry&rev=HEAD&metric=cosine")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rev=HEAD with metric=cosine: status %d, want 200: %s", resp.StatusCode, body)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("rev=HEAD with metric=cosine never reached the core: %v", err)
	}
	if !strings.Contains(string(raw), "--rev=HEAD\n") || strings.Contains(string(raw), "--metric=") {
		t.Fatalf("rev=HEAD with metric=cosine forwarded %q, want --rev=HEAD and no --metric", raw)
	}
}

// An unknown mode is refused: the tool advertises six, and a seventh is a 400, not the
// hybrid by default.
func TestSearchRefusesAnUnknownMode(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	core := writeScript(t, "cat <<'EOF'\n{\"workspace_id\":\"ws\",\"query\":\"x\",\"total\":0,\"hits\":[]}\nEOF\n")
	// startAPIProc registers the kill-and-wait cleanup; a second Wait on the same cmd
	// blocks forever.
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	// `exact` and `regex` were on this list until WS-59c landed them; what is left is a
	// mode no surface answers, and it must not silently answer hybrid.
	for _, m := range []string{"semantic", "intents", "exacts", "Exact", "commitss", "taskish"} {
		q := url.Values{"mode": {m}, "q": {"x"}}
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("mode=%s must be refused with 400, got %d", m, resp.StatusCode)
		}
	}
}

func TestSearchRejectsInvalidScanCaps(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	core := writeScript(t, "echo '{}'\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, tc := range []struct{ key, value string }{
		{"max_lines", "nope"}, {"max_bytes", "1MB"}, {"timeout_ms", "-1"},
	} {
		q := url.Values{"mode": {"exact"}, "q": {"x"}, tc.key: {tc.value}}
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s=%q: status %d, want 400", tc.key, tc.value, resp.StatusCode)
		}
	}
}

// The two scan modes reach the route and are answered, not refused (WS-59c): a mode the
// tool advertises must not be a 400, and the answer carries the scan's own shape.
func TestSearchRoutesTheScanModes(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	spans := `{"workspace_id":"ws","query":"x","total":1,"offset":0,"omitted":0,"hits":[],` +
		`"spans":[{"path":"a.go","line":3,"column":2,"byte":10,"len":1}],"bytes_scanned":42}`
	core := writeScript(t, "cat <<'EOF'\n"+spans+"\nEOF\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	for _, m := range []string{"exact", "regex"} {
		q := url.Values{"mode": {m}, "q": {"x"}, "max_lines": {"5"}, "max_bytes": {"1024"}}
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mode=%s must be answered, got %d: %s", m, resp.StatusCode, body)
		}
		if !strings.Contains(string(body), `"spans"`) {
			t.Errorf("mode=%s must carry the scan's spans: %s", m, body)
		}
	}
}

// scanSpans is a scan answer the fake core prints for every call.
const scanSpans = `{"workspace_id":"ws","query":"needle","total":1,"offset":0,"omitted":0,"hits":[],` +
	`"spans":[{"path":"a.go","line":1,"column":1,"byte":0,"len":6}],"bytes_scanned":6}`

// startSearchCore starts the API over a fake core that records its search argv in the
// returned file, and answers every call with scanSpans.
func startSearchCore(t *testing.T) (*apiProc, string) {
	t.Helper()
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	argsFile := dir + "/args"
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+scanSpans+"\nEOF\n")
	return startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core}), argsFile
}

// A query string that does not parse is refused whole, on the plain and the budgeted
// path. url.Values drops a pair split by ';' or carrying a bad %-escape, so a dropped
// max_bytes would scan the 4 MiB default under a cap the caller believes is in force.
// The raw strings are sent as written: url.Values.Encode() cannot produce them.
func TestSearchRefusesAMalformedQueryString(t *testing.T) {
	p, argsFile := startSearchCore(t)
	for _, raw := range []string{
		"q=needle&mode=exact&max_bytes=1;invalid",
		"q=needle&mode=exact&max_bytes=%zz",
		"q=nee%zzdle&mode=exact",
		"q=needle&mode=exact&max_bytes=1&max_chars=4000;x",
	} {
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + raw)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", raw, resp.StatusCode, body)
		}
	}
	if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(argsFile)
		t.Fatalf("a refused query must not reach the core: %v %q", err, raw)
	}
}

// The controls: the same caps, well formed, reach the core as flags on both paths.
func TestSearchPassesWellFormedScanCaps(t *testing.T) {
	p, argsFile := startSearchCore(t)
	for _, raw := range []string{
		"q=needle&mode=exact&max_bytes=1",
		"q=needle&mode=exact&max_bytes=1&max_chars=4000",
	} {
		_ = os.Remove(argsFile)
		resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?" + raw)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d, want 200: %s; log:\n%s", raw, resp.StatusCode, body, p.stderr.String())
		}
		args, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("%s: the core was not asked to search: %v", raw, err)
		}
		if !strings.Contains(string(args), "--max-bytes=1\n") {
			t.Errorf("%s: missing --max-bytes=1 in core args %q", raw, args)
		}
	}
}

// `mode=intent` without the operator's switch answers the deterministic hits and names
// the held lane; it never sends a fixture flag and never reaches a provider (WS-N34).
func TestSearchIntentIsHeldByDefault(t *testing.T) {
	dir := t.TempDir()
	seedCoreWorkspace(t, dir, "ws")
	argsFile := dir + "/intent-held-args"
	reply := `{"workspace_id":"ws","query":"behavior","total":0,"hits":[]}`
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+reply+"\nEOF\n")
	p := startAPIProc(t, map[string]string{"XMUSTARD_DATA_DIR": dir, "XMUSTARD_CORE_BIN": core})

	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?mode=intent&q=behavior")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mode=intent: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	var out struct {
		Degradations []string `json:"degradations"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Degradations) != 1 || out.Degradations[0] != "semantic_unavailable" {
		t.Fatalf("a held lane must report only semantic_unavailable, got %v", out.Degradations)
	}
	args, readErr := os.ReadFile(argsFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(args), "--intent-") {
		t.Fatalf("a held lane sent a provider flag: %q", args)
	}
}

// With the switch, the recorded notice and a recording in force, the route forwards the
// fixture and question the operator selected (WS-N34).
func TestSearchIntentSendsTheOperatorFixture(t *testing.T) {
	dir := t.TempDir()
	// The workspace root is the data directory: the fixture lives outside it, because a
	// recording inside a repository is refused (a repository file never selects egress).
	root := dir
	snap, _ := json.Marshal(map[string]any{"workspace": map[string]any{"workspace_id": "ws", "root_path": root}})
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", "ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspaces", "ws", "snapshot.json"), snap, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceops.RecordSemanticNotice(dir); err != nil {
		t.Fatal(err)
	}
	fixtureDir := t.TempDir()
	fixture := filepath.Join(fixtureDir, "intent.json")
	if err := os.WriteFile(fixture, []byte(`{"behavior":{"file:a.go":0.9}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	argsFile := dir + "/intent-enabled-args"
	reply := `{"workspace_id":"ws","query":"behavior","total":0,"hits":[]}`
	core := writeScript(t, "if [ \"$1\" = search ]; then printf '%s\\n' \"$@\" > "+argsFile+"; fi\ncat <<'EOF'\n"+reply+"\nEOF\n")
	p := startAPIProc(t, map[string]string{
		"XMUSTARD_DATA_DIR":                dir,
		"XMUSTARD_CORE_BIN":                core,
		workspaceops.SemanticEnabledEnv:    "1",
		workspaceops.SemanticFixtureEnv:    fixture,
		workspaceops.SemanticQuestionIDEnv: "behavior",
	})

	resp, err := testClient.Get(p.base + "/api/workspaces/ws/search?mode=intent&q=behavior")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mode=intent: status %d; log:\n%s", resp.StatusCode, p.stderr.String())
	}
	args, readErr := os.ReadFile(argsFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, want := range []string{"--intent-fixture=" + fixture, "--intent-question=behavior"} {
		if !strings.Contains(string(args), want+"\n") {
			t.Fatalf("an enabled lane must send %q, got %q", want, args)
		}
	}
	var out struct {
		Degradations []string `json:"degradations"`
	}
	resp2, err := testClient.Get(p.base + "/api/workspaces/ws/search?mode=intent&q=behavior")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if err := json.NewDecoder(resp2.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	for _, d := range out.Degradations {
		if d == "semantic_unavailable" {
			t.Fatalf("an enabled lane must not be held: %v", out.Degradations)
		}
	}
}
