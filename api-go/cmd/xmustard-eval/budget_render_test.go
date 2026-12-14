package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"xmustard/api-go/internal/evidence"
)

// coreSearchPage is a core search result shaped like `xmustard-core search` output:
// n hits of a page of a longer ranking, each with a snippet of snippetChars characters.
func coreSearchPage(n, total, snippetChars int) json.RawMessage {
	hits := make([]map[string]any, n)
	for i := range hits {
		hits[i] = map[string]any{
			"kind": "symbol", "name": fmt.Sprintf("handlér%02d", i), "path": fmt.Sprintf("pkg/file%02d.go", i),
			"line": 3, "lines": []int{3, 9}, "uid": fmt.Sprintf("uid-%02d", i), "score": 0.03,
			"scores": map[string]float64{"rrf": 0.03, "rerank": 0.2}, "lanes_matched": []string{"bm25", "name"},
			"reasons": []string{"bm25: body match", "name: handler"}, "reason": "bm25: body match · name: handler",
			"snippet": []map[string]any{{"line": 3, "text": "3: " + strings.Repeat("é", snippetChars)}},
		}
	}
	b, _ := json.Marshal(map[string]any{
		"workspace_id": "ws", "query": "request handler", "total": total, "offset": 0, "omitted": total - n,
		"hits": hits, "degradations": []string{},
		"coverage":     map[string]any{"complete": true, "losses": []any{}},
		"freshness":    map[string]any{"status": "fresh", "dirty_paths_touching_result": []string{}},
		"generated_at": "2026-12-14T00:00:00Z",
	})
	return b
}

func renderLines(t *testing.T, maxChars int, inputs ...renderInput) []renderOutput {
	t.Helper()
	var in bytes.Buffer
	for _, i := range inputs {
		b, _ := json.Marshal(i)
		in.Write(b)
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	if err := budgetRender(&in, &out, maxChars); err != nil {
		t.Fatal(err)
	}
	var rows []renderOutput
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r renderOutput
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("output line %q: %v", line, err)
		}
		rows = append(rows, r)
	}
	return rows
}

// A page that does not fit max_chars is reduced by the search ladder, reports what the
// budget did and names a recovery URI of the production shape; its length is counted in
// characters, not bytes.
func TestBudgetRenderFitsAPageToTheSearchLadder(t *testing.T) {
	rows := renderLines(t, 8000, renderInput{WorkspaceID: "ws", Query: "request handler", Result: coreSearchPage(10, 40, 900)})
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	r := rows[0]
	if r.Chars != utf8.RuneCountInString(r.Text) || r.Chars == len(r.Text) {
		t.Fatalf("chars %d must count runes of a text with multi-byte runes (%d bytes)", r.Chars, len(r.Text))
	}
	if len(r.Text) > 8000 {
		t.Fatalf("rendered %d bytes, over max_chars 8000", len(r.Text))
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(r.Text), &v); err != nil {
		t.Fatal(err)
	}
	report, ok := v["output_budget"].(map[string]any)
	if !ok {
		t.Fatalf("no output_budget report: %s", r.Text)
	}
	if want := evidence.ResourceURI(fixedRecoveryHandle, "ws"); report["recover_uri"] != want {
		t.Fatalf("recover_uri = %v, want %v", report["recover_uri"], want)
	}
	if len(fixedRecoveryHandle) != len(evidence.HandlePrefix)+43 {
		t.Fatalf("the fixed handle must have a production handle's length: %q", fixedRecoveryHandle)
	}
	if c, _ := v["next_cursor"].(string); c == "" {
		t.Fatalf("a page of a longer ranking continues at a next_cursor: %s", r.Text)
	}
}

// A page that fits is returned in the API's page shape: next_cursor added by the page
// shape, the ladder applying nothing.
func TestBudgetRenderKeepsAFittingPageInTheAPIShape(t *testing.T) {
	rows := renderLines(t, 8000,
		renderInput{WorkspaceID: "ws", Query: "request handler", Result: coreSearchPage(2, 5, 10)},
		renderInput{WorkspaceID: "ws", Query: "request handler", Result: coreSearchPage(2, 2, 10)})
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	var more, last map[string]any
	if err := json.Unmarshal([]byte(rows[0].Text), &more); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(rows[1].Text), &last); err != nil {
		t.Fatal(err)
	}
	if c, _ := more["next_cursor"].(string); c == "" {
		t.Fatalf("total 5 > 2 hits: next_cursor expected: %s", rows[0].Text)
	}
	if _, ok := last["next_cursor"]; ok {
		t.Fatalf("the whole ranking returned: no next_cursor: %s", rows[1].Text)
	}
	if hits, _ := more["hits"].([]any); len(hits) != 2 {
		t.Fatalf("a fitting page keeps its hits: %s", rows[0].Text)
	}
	// the API writes keys in its page struct's order, not the core's (the fixture's
	// keys are in map order, coverage first)
	if !strings.HasPrefix(rows[0].Text, `{"workspace_id":"ws","query":"request handler","total":5,"offset":0,"omitted":3,`) {
		t.Fatalf("not the API page shape: %.120s", rows[0].Text)
	}
}

func TestBudgetRenderRefusesBadInput(t *testing.T) {
	for name, line := range map[string]string{
		"not json":     "{",
		"no workspace": `{"query":"q","result":{"hits":[]}}`,
		"no result":    `{"workspace_id":"ws","query":"q"}`,
	} {
		var out bytes.Buffer
		if err := budgetRender(strings.NewReader(line+"\n"), &out, 8000); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var stderr bytes.Buffer
	if code := realMain([]string{"budget-render", "--max-chars", "10"}, strings.NewReader(""), &bytes.Buffer{}, &stderr); code != 2 {
		t.Fatalf("a max_chars below the contract's floor exits 2, got %d (%s)", code, stderr.String())
	}
}
