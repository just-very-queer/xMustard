package toolbudget

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"xmustard/api-go/internal/workspaceops"
)

// envelopeMembers are coverage and freshness shaped like the core's, with lists the
// signal_counts rung reduces.
func envelopeMembers(losses, dirty int) map[string]any {
	lossList := make([]map[string]any, losses)
	for i := range lossList {
		lossList[i] = map[string]any{"path": fmt.Sprintf("pkg/lost_%03d.go", i), "reason": "lexical_fallback", "content_indexed": true}
	}
	dirtyList := make([]string, dirty)
	for i := range dirtyList {
		dirtyList[i] = fmt.Sprintf("pkg/dirty_%03d.go", i)
	}
	return map[string]any{
		"coverage": map[string]any{"complete": false, "truncated": false, "indexed_files": 568,
			"loss_counts": map[string]any{"lexical_fallback": losses}, "losses": lossList,
			"languages": map[string]any{"go": map[string]int{"supported": 590, "failed": 6}, "rust": map[string]int{"supported": 77, "failed": 5},
				"python": map[string]int{"supported": 8, "failed": 2}},
			"source_identity": map[string]any{"head": "452da1e09e2c230b829c1d824bd82f83fa187dec", "identity_complete": true,
				"key": "a156582ef7dd69692cf8bae19d43cd2ba01007676dce6106b1c1f3a1db27afe4", "limitations": 0,
				"parser_version": "xm-index-2;ts-abi-15;rust-0.24", "stable": true},
			"work": map[string]any{"graph_cache": "hit", "files_parsed": 0, "files_reused": 568}},
		"freshness": map[string]any{"source": "index", "status": "current", "dirty_paths_touching_result": dirtyList,
			"refresh": map[string]any{"reparsed": 568, "reresolved": 568, "escalated": false}},
	}
}

// searchResult is a hybrid search page shaped like the core's: every hit with three
// snippet windows, reasons (and their joined reason), scores and lanes.
func searchResult(hits, nameLen int) map[string]any {
	list := make([]map[string]any, hits)
	for i := range list {
		name := fmt.Sprintf("Func%03d", i) + strings.Repeat("x", nameLen)
		reasons := []string{"normalized identifier match: " + name, "window coverage 2/3 query words at lines 10-12", "bm25: every query term in the chunk"}
		var snip []map[string]any
		for w := range 3 {
			snip = append(snip, map[string]any{"line": 10 + w, "text": fmt.Sprintf("%d: func %s() {\n%d:   body line of the function %03d\n%d: }", 9+w, name, 10+w, i, 11+w)})
		}
		list[i] = map[string]any{
			"kind": "symbol", "name": name, "path": "pkg/" + strings.Repeat("d", nameLen) + fmt.Sprintf("/file_%03d.go", i%4), "line": 10 + i, "lines": []int{9, 30},
			"uid": "Function:pkg/file.go:" + name, "score": 0.05, "scores": map[string]any{"bm25": 8.9, "name": 7.9, "rrf": 0.02},
			"lanes_matched": []string{"bm25", "name"}, "reasons": reasons, "reason": strings.Join(reasons, " · "), "snippet": snip,
		}
	}
	r := map[string]any{"workspace_id": "ws", "query": "retry backoff", "total": 40, "offset": 0, "omitted": 40 - hits,
		"hits": list, "degradations": []string{"query terms past the first 12 are not searched"}, "generated_at": "t",
		"next_cursor": "ORIGINAL"}
	for k, v := range envelopeMembers(6, 3) {
		r[k] = v
	}
	return r
}

type applied struct {
	out map[string]any
	rep report
	raw []byte
}

func run(t *testing.T, tool string, result map[string]any, req Request, page Page, retain func() Recovery) applied {
	t.Helper()
	spec, ok := For(tool)
	if !ok {
		t.Fatalf("no spec for %s", tool)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	out, err := spec.Apply(raw, req, page, retain)
	if err != nil {
		t.Fatal(err)
	}
	out = append([]byte(nil), out...)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	var rep report
	if req.MaxChars > 0 {
		b, _ := json.Marshal(got[ReportMember])
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.UsedChars != len(out) {
			t.Fatalf("used_chars %d, output is %d bytes", rep.UsedChars, len(out))
		}
		if rep.OverBudget != (len(out) > req.MaxChars) {
			t.Fatalf("over_budget=%v for %d bytes against %d", rep.OverBudget, len(out), req.MaxChars)
		}
	}
	return applied{got, rep, out}
}

func cursorAt(offset int) string { return fmt.Sprintf("C%d", offset) }

// fullSize is the size of result budgeted at the largest max_chars: where a walk down
// the ladder starts.
func fullSize(t *testing.T, tool string, result map[string]any) int {
	t.Helper()
	return len(run(t, tool, result, Request{MaxChars: MaxMaxChars}, Page{Cursor: cursorAt}, nil).raw)
}

func TestSmallResultIsReturnedInFull(t *testing.T) {
	r := searchResult(2, 0)
	a := run(t, "search", r, Request{MaxChars: 65536}, Page{Cursor: cursorAt}, nil)
	if a.rep.DegradedStage != "full" || len(a.rep.Stages) != 0 || a.rep.Docs != "" {
		t.Fatalf("a fitting result is not reduced: %+v", a.rep)
	}
	if hits := a.out["hits"].([]any); len(hits) != 2 || hits[0].(map[string]any)["reason"] == nil {
		t.Fatalf("hits changed: %v", hits)
	}
	if a.out["has_more"] != true || a.out["next_cursor"] != "ORIGINAL" {
		t.Fatalf("the producer's cursor must stand when nothing was cut: %v %v", a.out["has_more"], a.out["next_cursor"])
	}
}

func TestSerializedEscapingFitsAndRebudgetingIsStable(t *testing.T) {
	result := searchResult(8, 0)
	for _, hit := range result["hits"].([]map[string]any) {
		for _, window := range hit["snippet"].([]map[string]any) {
			window["text"] = strings.Repeat("\"\\\n\x00", 120)
		}
	}
	first := run(t, "search", result, Request{MaxChars: MinMaxChars}, Page{Cursor: cursorAt}, nil)
	if first.rep.OverBudget {
		t.Fatalf("escaped result exceeds %d bytes: %d", MinMaxChars, len(first.raw))
	}
	spec, _ := For("search")
	second, err := spec.Apply(first.raw, Request{MaxChars: MinMaxChars}, Page{Cursor: cursorAt}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(second) != string(first.raw) {
		t.Fatalf("re-budgeting changed the serialized result\nfirst:  %s\nsecond: %s", first.raw, second)
	}
}

func TestRebudgetPreservesPriorStagesAndRecoveryHandle(t *testing.T) {
	retained := 0
	first := run(t, "search", searchResult(20, 250), Request{MaxChars: 4000}, Page{Cursor: cursorAt}, func() Recovery {
		retained++
		return Recovery{URI: "/recover/original", Handle: "original"}
	})
	if first.rep.RecoverHandle != "original" || len(first.rep.Stages) == 0 {
		t.Fatalf("initial budget did not retain recovery: %+v", first.rep)
	}
	spec, _ := For("search")
	secondRaw, err := spec.Apply(first.raw, Request{MaxChars: MinMaxChars}, Page{Cursor: cursorAt}, func() Recovery {
		retained++
		return Recovery{URI: "/recover/rebudgeted", Handle: "rebudgeted"}
	})
	if err != nil {
		t.Fatal(err)
	}
	var second struct {
		Budget report `json:"output_budget"`
	}
	if err := json.Unmarshal(secondRaw, &second); err != nil {
		t.Fatal(err)
	}
	if retained != 1 || second.Budget.RecoverHandle != "original" || second.Budget.RecoverURI != "/recover/original" {
		t.Fatalf("rebudget replaced original recovery: retained=%d budget=%+v", retained, second.Budget)
	}
	for _, stage := range first.rep.Stages {
		if !slices.Contains(second.Budget.Stages, stage) {
			t.Fatalf("rebudget lost inherited stage %q: %v", stage, second.Budget.Stages)
		}
	}
	if len(second.Budget.Stages) <= len(first.rep.Stages) {
		t.Fatalf("rebudget did not record its additional reduction: first=%v second=%v", first.rep.Stages, second.Budget.Stages)
	}
}

func TestTenThousandImpactRowsCountExactWireBytes(t *testing.T) {
	items := make([]map[string]any, 10_000)
	for i := range items {
		items[i] = map[string]any{"name": fmt.Sprintf("caller_%05d", i), "path": fmt.Sprintf("pkg/nested/file_%05d.go", i), "line": i + 1}
	}
	result := map[string]any{"symbol": "Target", "by_depth": []any{map[string]any{
		"depth": 1, "label": "WILL BREAK", "total": len(items), "offset": 0, "items": items,
	}}, "counts": map[string]any{"total": len(items)}, "risk": "HIGH"}
	out := run(t, "impact", result, Request{MaxChars: MaxMaxChars}, Page{}, nil)
	if out.rep.OverBudget || out.rep.UsedChars != len(out.raw) {
		t.Fatalf("budget reports %d bytes for a %d-byte wire result (over=%v)", out.rep.UsedChars, len(out.raw), out.rep.OverBudget)
	}
}

// Every rung of the search ladder is reached, and named, as max_chars shrinks; the
// stage never moves back up, and the signals survive every stage.
func TestEachSearchStageIsReachedAndNamed(t *testing.T) {
	r := searchResult(10, 600)
	rungs := searchLadders[0].Rungs
	seen := map[string]bool{}
	last := -1
	for mc := fullSize(t, "search", r); mc >= MinMaxChars; mc -= 50 {
		a := run(t, "search", r, Request{MaxChars: mc}, Page{Cursor: cursorAt}, nil)
		stage := a.rep.DegradedStage
		idx := slices.IndexFunc(rungs, func(x Rung) bool { return x.Name == stage })
		if stage != "full" && idx < 0 {
			t.Fatalf("unknown stage %q", stage)
		}
		if idx < last {
			t.Fatalf("stage moved back from %s to %s at max_chars=%d", rungs[last].Name, stage, mc)
		}
		last = max(last, idx)
		seen[stage] = true
		for _, k := range []string{"total", "omitted", "degradations", "coverage", "freshness", "query"} {
			if _, ok := a.out[k]; !ok {
				t.Fatalf("stage %s dropped %s", stage, k)
			}
		}
		cov := a.out["coverage"].(map[string]any)
		if cov["complete"] != false || cov["loss_counts"] == nil {
			t.Fatalf("stage %s dropped a coverage signal: %v", stage, cov)
		}
		if a.out["freshness"].(map[string]any)["status"] != "current" {
			t.Fatalf("stage %s dropped freshness.status", stage)
		}
		if !a.rep.OverBudget && len(a.raw) > mc {
			t.Fatalf("stage %s: %d bytes over %d without over_budget", stage, len(a.raw), mc)
		}
	}
	for _, r := range rungs {
		if !seen[r.Name] {
			t.Errorf("rung %s never reached (seen %v)", r.Name, seen)
		}
	}
}

func TestSearchRungsShapeHits(t *testing.T) {
	r := searchResult(10, 0)
	full := run(t, "search", r, Request{MaxChars: MaxMaxChars}, Page{}, nil)
	size := len(full.raw)
	// find the stage just past one_snippet: every hit keeps one window, no reason
	for max := size - 1; max > MinMaxChars; max -= 25 {
		a := run(t, "search", r, Request{MaxChars: max}, Page{Cursor: cursorAt}, nil)
		if a.rep.DegradedStage != "one_snippet" {
			continue
		}
		for _, h := range a.out["hits"].([]any) {
			hit := h.(map[string]any)
			if _, ok := hit["reason"]; ok {
				t.Fatal("one_snippet keeps reason")
			}
			if n := len(hit["snippet"].([]any)); n != 1 {
				t.Fatalf("one_snippet kept %d windows", n)
			}
			if hit["reasons"] == nil || hit["scores"] == nil {
				t.Fatal("one_snippet dropped reasons or scores")
			}
		}
		return
	}
	t.Fatal("one_snippet never reached")
}

func TestTrimmedPageContinuesAtTheFirstHitNotReturned(t *testing.T) {
	r := searchResult(10, 600)
	r["offset"] = 20
	for max := 12000; max >= MinMaxChars; max -= 100 {
		a := run(t, "search", r, Request{MaxChars: max}, Page{Offset: 20, Cursor: cursorAt}, nil)
		if a.rep.DegradedStage != "trimmed" {
			continue
		}
		kept := len(a.out["hits"].([]any))
		if kept == 0 || kept >= 10 {
			t.Fatalf("trimmed kept %d hits", kept)
		}
		if a.out["has_more"] != true || a.out["next_cursor"] != cursorAt(20+kept) {
			t.Fatalf("has_more=%v next_cursor=%v, want C%d", a.out["has_more"], a.out["next_cursor"], 20+kept)
		}
		lr := a.rep.Lists["hits"]
		if lr.Kept != kept || lr.Total != 10 || lr.State != "trimmed" || len(lr.By) == 0 {
			t.Fatalf("list report %+v", lr)
		}
		if a.out["offset"] != float64(20) {
			t.Fatalf("the producer's offset must stand: %v", a.out["offset"])
		}
		return
	}
	t.Fatal("trimmed never reached")
}

// A trimmed rung cuts hits, so the producer's page `omitted` (the ranked hits
// after the page) understates what the delivered answer left out. `omitted` is
// total - the page's offset - the hits actually delivered, at any offset and at
// every rung that returns hits; with nothing cut it is the producer's own value
// (WS-FIX-18).
func TestOmittedCountsTheHitsAfterThePage(t *testing.T) {
	for _, offset := range []int{0, 20} {
		r := searchResult(10, 600)
		r["offset"] = offset
		producer := 40 - offset - 10 // hits after this page
		r["omitted"] = producer
		full := run(t, "search", r, Request{MaxChars: MaxMaxChars}, Page{Offset: offset, Cursor: cursorAt}, nil)
		if got := full.out["omitted"]; got != float64(producer) {
			t.Fatalf("offset %d uncut omitted=%v, want the producer's %d", offset, got, producer)
		}
		sawTrimmed := false
		for max := fullSize(t, "search", r); max >= MinMaxChars; max -= 25 {
			a := run(t, "search", r, Request{MaxChars: max}, Page{Offset: offset, Cursor: cursorAt}, nil)
			delivered := 0
			if h, ok := a.out["hits"].([]any); ok {
				delivered = len(h)
			}
			if a.out["total"] == nil {
				continue
			}
			want := a.out["total"].(float64) - float64(offset) - float64(delivered)
			if got := a.out["omitted"]; got != want {
				t.Fatalf("offset %d stage %s max_chars %d: omitted=%v, want total-offset-len(hits)=%v (delivered %d)",
					offset, a.rep.DegradedStage, max, got, want, delivered)
			}
			if a.rep.DegradedStage == "trimmed" {
				sawTrimmed = true
				if delivered == 0 || delivered == 10 {
					t.Fatalf("offset %d trimmed delivered %d of 10 page hits", offset, delivered)
				}
			}
		}
		if !sawTrimmed {
			t.Fatalf("offset %d never reached the trimmed stage", offset)
		}
	}
}

// A producer need not describe its page by total - offset - delivered.
// WorkspaceSearchReranked re-ranks a fused page, sets total to the hits it
// returned and keeps the core's omitted count for the hits it never fetched, so
// here total - offset - delivered is 0 while omitted is the producer's real 27.
// The rewrite is the budget's own arithmetic about a list it cut, so it runs only
// when the paged list was cut, and the producer's value stands otherwise
// (WS-FIX-18).
func TestOmittedStandsWhenTheBudgetCutNoHits(t *testing.T) {
	// The largest budget fits the whole page, so no rung cut anything and the
	// producer's 27 must survive the render.
	r := searchResult(10, 600)
	r["total"] = 10 // the rerank producer reports the hits it returned
	r["omitted"] = 27
	uncut := run(t, "search", r, Request{MaxChars: MaxMaxChars}, Page{Offset: 0, Cursor: cursorAt}, nil)
	if len(uncut.out["hits"].([]any)) != 10 {
		t.Fatalf("the uncut page delivered %d hits, want all 10", len(uncut.out["hits"].([]any)))
	}
	if uncut.rep.DegradedStage != "full" {
		t.Fatalf("the uncut page reached stage %q, want full", uncut.rep.DegradedStage)
	}
	if got := uncut.out["omitted"]; got != float64(27) {
		t.Fatalf("an uncut rerank page's omitted=%v, want the producer's 27", got)
	}
	// A budget small enough to cut the list is the budget's own arithmetic, and
	// it counts from the delivered hits.
	sawCut := false
	for max := fullSize(t, "search", r); max >= MinMaxChars; max -= 25 {
		a := run(t, "search", r, Request{MaxChars: max}, Page{Offset: 0, Cursor: cursorAt}, nil)
		hits, ok := a.out["hits"].([]any)
		if !ok {
			continue
		}
		delivered := len(hits)
		if delivered == 10 {
			continue
		}
		sawCut = true
		if want := 10 - delivered; a.out["omitted"] != float64(want) {
			t.Fatalf("cut page delivered %d hits: omitted=%v, want %v", delivered, a.out["omitted"], want)
		}
		break
	}
	if !sawCut {
		t.Fatal("the ladder never cut the page, so the cut case was never asserted")
	}
}

// The omitted rewrite is scoped to the hybrid search envelope: only the paged
// hits list is the ranked list that top-level total and offset describe. A cut
// page of any other list carrying an omitted member keeps the producer's value
// (WS-FIX-18).
func TestOmittedRewriteIsScopedToTheHybridHitsEnvelope(t *testing.T) {
	// explain's directory shape is paged on files and carries its own omitted
	// member; the files are long enough that the smallest budget cuts the list.
	files := make([]any, 6)
	for i := range files {
		syms := make([]any, 4)
		for j := range syms {
			syms[j] = map[string]any{"name_path": fmt.Sprintf("pkg/Pkg%d.Fn%02d%s", i, j, strings.Repeat("y", 200)),
				"kind": "Function", "line": 10 + j, "lines": []int{10, 90}, "uid": fmt.Sprintf("Function:pkg/f%d.go:F%d", i, j)}
		}
		files[i] = map[string]any{"path": fmt.Sprintf("pkg/dir%02d/file%03d.go", i, i),
			"lang": "go", "symbols": syms, "summary": strings.Repeat("s", 300)}
	}
	res := map[string]any{"path": "pkg", "total": 40, "offset": 5, "omitted": 77, "files_total": 6, "files": files}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := For("explain")
	cut := false
	for max := len(raw); max >= MinMaxChars; max -= 25 {
		out, err := spec.Apply(raw, Request{MaxChars: max}, Page{Cursor: cursorAt}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("output is not JSON: %v", err)
		}
		if got["omitted"] != float64(77) {
			t.Fatalf("max_chars %d: a non-hybrid result's omitted was rewritten: %v", max, got["omitted"])
		}
		var kept int
		if fl, ok := got["files"].([]any); ok {
			kept = len(fl)
		}
		if kept < len(files) {
			cut = true
			break
		}
	}
	if !cut {
		t.Fatal("explain's files list was never cut, so the scoped rewrite was never exercised on a cut page")
	}
}

func TestCountsRungGroupsByPath(t *testing.T) {
	r := searchResult(10, 600)
	for max := 8000; max >= MinMaxChars; max -= 50 {
		a := run(t, "search", r, Request{MaxChars: max}, Page{Cursor: cursorAt}, nil)
		if a.rep.DegradedStage != "counts" {
			continue
		}
		if _, ok := a.out["hits"]; ok {
			t.Fatal("counts keeps hits")
		}
		by := a.out["hits_by_path"].(map[string]any)
		total := 0
		for _, v := range by {
			total += int(v.(float64))
		}
		if total != 10 || len(by) != 4 {
			t.Fatalf("hits_by_path %v", by)
		}
		if a.out["next_cursor"] != nil {
			// offset 0 with nothing kept: no item was ever returned, so there is no
			// valid next offset to sign (has_more/recover_uri still report the cut).
			t.Fatalf("counts at the first page issues no cursor: %v", a.out["next_cursor"])
		}
		return
	}
	t.Fatal("counts never reached")
}

func TestSignalCountsKeepFlagsAndReportLengths(t *testing.T) {
	r := searchResult(10, 600)
	for mc := fullSize(t, "search", r); mc >= MinMaxChars; mc -= 50 {
		a := run(t, "search", r, Request{MaxChars: mc}, Page{Cursor: cursorAt}, nil)
		if a.rep.DegradedStage != "signal_counts" {
			continue
		}
		cov := a.out["coverage"].(map[string]any)
		if _, ok := cov["losses"]; ok {
			t.Fatal("signal_counts keeps coverage.losses")
		}
		if cov["complete"] != false || cov["indexed_files"] != float64(568) {
			t.Fatalf("signal_counts dropped a coverage scalar: %v", cov)
		}
		if a.rep.Signals["coverage.losses"] != 6 || a.rep.Signals["freshness.dirty_paths_touching_result"] != 3 {
			t.Fatalf("signals %v", a.rep.Signals)
		}
		return
	}
	t.Fatal("signal_counts never reached")
}

func TestSignalFlagsKeepScalarsAndLossCounts(t *testing.T) {
	r := searchResult(10, 600)
	for mc := fullSize(t, "search", r); mc >= MinMaxChars; mc -= 50 {
		a := run(t, "search", r, Request{MaxChars: mc}, Page{Cursor: cursorAt}, nil)
		if a.rep.DegradedStage != "signal_flags" {
			continue
		}
		cov := a.out["coverage"].(map[string]any)
		if _, ok := cov["languages"]; ok {
			t.Fatal("signal_flags keeps coverage.languages")
		}
		if cov["loss_counts"] == nil || cov["complete"] != false || cov["indexed_files"] != float64(568) ||
			cov["work"].(map[string]any)["graph_cache"] != "hit" {
			t.Fatalf("signal_flags dropped a kept member: %v", cov)
		}
		// the third kept nested object: whether the source identity was stable
		si, ok := cov["source_identity"].(map[string]any)
		if !ok {
			t.Fatalf("signal_flags dropped coverage.source_identity: %v", cov)
		}
		if si["stable"] != true || si["identity_complete"] != true || si["head"] != "452da1e09e2c230b829c1d824bd82f83fa187dec" ||
			si["key"] != "a156582ef7dd69692cf8bae19d43cd2ba01007676dce6106b1c1f3a1db27afe4" || si["limitations"] != float64(0) {
			t.Fatalf("signal_flags reduced coverage.source_identity: %v", si)
		}
		fr := a.out["freshness"].(map[string]any)
		if _, ok := fr["refresh"]; ok || fr["status"] != "current" {
			t.Fatalf("freshness: %v", fr)
		}
		if a.rep.Signals["coverage.languages"] != 3 || a.rep.Signals["freshness.refresh"] != 3 || a.rep.Signals["coverage.losses"] != 6 {
			t.Fatalf("signals %v", a.rep.Signals)
		}
		if _, ok := a.rep.Signals["coverage.loss_counts"]; ok || a.rep.Signals["coverage.work"] != 0 {
			t.Fatal("a kept member is not reported as removed")
		}
		if _, ok := a.rep.Signals["coverage.source_identity"]; ok {
			t.Fatal("signal_flags reports the kept coverage.source_identity as removed")
		}
		return
	}
	t.Fatal("signal_flags never reached")
}

// explain pages its list itself: the page is cut first, then fitted.
func TestSlicedPageAndCursor(t *testing.T) {
	long := strings.Repeat("n", 1800)
	syms := make([]map[string]any, 12)
	for i := range syms {
		syms[i] = map[string]any{"name_path": fmt.Sprintf("Type%02d%s", i, long), "kind": "Struct", "lines": []int{i * 10, i*10 + 9},
			"children": []map[string]any{{"name_path": fmt.Sprintf("Type%02d/method%s", i, long), "kind": "Method", "lines": []int{i*10 + 1, i*10 + 3}}}}
	}
	var files []string
	for i := range 20 {
		files = append(files, fmt.Sprintf("pkg/%s/file_%02d.go", long[:60], i))
	}
	res := map[string]any{"path": "pkg/a.go", "symbols": syms, "symbols_total": 12, "symbols_by_kind": map[string]int{"Struct": 12},
		"cluster": map[string]any{"cluster_id": 1, "label": "pkg", "size": 20, "files": files}}
	a := run(t, "explain", res, Request{}, Page{Slice: true, Offset: 2, Limit: 3, Cursor: cursorAt}, nil)
	got := a.out["symbols"].([]any)
	if len(got) != 3 || !strings.HasPrefix(got[0].(map[string]any)["name_path"].(string), "Type02") {
		t.Fatalf("page %v", got)
	}
	if a.out["has_more"] != true || a.out["next_cursor"] != cursorAt(5) || a.out["offset"] != float64(2) {
		t.Fatalf("paging members: %v %v %v", a.out["has_more"], a.out["next_cursor"], a.out["offset"])
	}
	if _, ok := a.out[ReportMember]; ok {
		t.Fatal("paging alone adds no report")
	}
	last := run(t, "explain", res, Request{}, Page{Slice: true, Offset: 9, Limit: 5, Cursor: cursorAt}, nil)
	if last.out["has_more"] != false || last.out["next_cursor"] != nil || len(last.out["symbols"].([]any)) != 3 {
		t.Fatalf("last page: %v", last.out)
	}
	// budgeted: the cluster trims first, then children go, then fewer symbols
	var stages []string
	for mc := 40000; mc >= MinMaxChars; mc -= 20 {
		b := run(t, "explain", res, Request{MaxChars: mc}, Page{Slice: true, Offset: 2, Limit: 8, Cursor: cursorAt}, nil)
		if !slices.Contains(stages, b.rep.DegradedStage) {
			stages = append(stages, b.rep.DegradedStage)
		}
		if b.rep.DegradedStage == "trimmed" {
			kept := len(b.out["symbols"].([]any))
			if b.out["next_cursor"] != cursorAt(2+kept) {
				t.Fatalf("trimmed page continues at %v, want C%d", b.out["next_cursor"], 2+kept)
			}
		}
		if b.rep.DegradedStage == "counts" {
			if _, ok := b.out["symbols"]; ok || b.out["symbols_by_kind"] == nil {
				t.Fatalf("counts keeps only symbols_by_kind: %v", b.out)
			}
		}
		if cl, ok := b.out["cluster"].(map[string]any); !ok || cl["size"] != float64(20) {
			t.Fatalf("the cluster object and its size stay: %v", b.out["cluster"])
		}
	}
	want := []string{"full", "cluster_trimmed", "depth0", "trimmed", "counts"}
	if !slices.Equal(stages, want) {
		t.Fatalf("explain stages %v, want %v", stages, want)
	}
}

func TestRecoveryIsNamedOnlyWhenReduced(t *testing.T) {
	calls := 0
	retain := func() Recovery { calls++; return Recovery{Handle: "h1", URI: "xmustard://evidence/h1"} }
	a := run(t, "search", searchResult(2, 0), Request{MaxChars: MaxMaxChars}, Page{}, retain)
	if calls != 0 || a.rep.RecoverURI != "" {
		t.Fatalf("retained a full result: calls=%d %+v", calls, a.rep)
	}
	b := run(t, "search", searchResult(10, 600), Request{MaxChars: 4000}, Page{Cursor: cursorAt}, retain)
	if calls != 1 || b.rep.RecoverURI != "xmustard://evidence/h1" || b.rep.RecoverHandle != "h1" || b.rep.Docs != DocsURI || b.rep.More == "" {
		t.Fatalf("calls=%d report %+v", calls, b.rep)
	}
	u := run(t, "search", searchResult(10, 600), Request{MaxChars: 4000}, Page{},
		func() Recovery { return Recovery{Unavailable: "not a delivered call"} })
	if u.rep.RecoverUnavailable != "not a delivered call" {
		t.Fatalf("unavailable recovery not named: %+v", u.rep)
	}
}

func TestImpactBlastRadiusTrimsNearestFirst(t *testing.T) {
	impacted := make([]map[string]any, 300)
	for i := range impacted {
		impacted[i] = map[string]any{"path": fmt.Sprintf("internal/pkg%02d/file_%03d.go", i%17, i), "distance": 1 + i/100}
	}
	res := map[string]any{"symbol": "Capture", "defined_in": []string{"internal/evidence/store.go"}, "impacted": impacted,
		"impacted_count": 300, "max_depth": 4}
	for k, v := range envelopeMembers(2, 1) {
		res[k] = v
	}
	a := run(t, "impact", res, Request{MaxChars: 8000}, Page{}, nil)
	if a.rep.DegradedStage != "trimmed" {
		t.Fatalf("stage %s", a.rep.DegradedStage)
	}
	got := a.out["impacted"].([]any)
	if got[0].(map[string]any)["distance"] != float64(1) || len(got) >= 300 {
		t.Fatalf("impacted %d items", len(got))
	}
	lr := a.rep.Lists["impacted"]
	if lr.Total != 300 || lr.By["1"] != 100 || lr.By["3"] != 100 {
		t.Fatalf("list report %+v", lr)
	}
	if _, ok := a.out["has_more"]; ok {
		t.Fatal("impact has no paged list: no has_more member (WS-35 pages impact)")
	}
	small := run(t, "impact", res, Request{MaxChars: MinMaxChars}, Page{}, nil)
	if small.rep.OverBudget || small.out["impacted_count"] != float64(300) || small.out["coverage"] == nil {
		t.Fatalf("at the floor: %s", small.raw)
	}
}

// The WS-35 impact v2 shape: every depth tier keeps the same leading items.
func TestByDepthTiersKeepTheirFirstItems(t *testing.T) {
	var tiers []map[string]any
	for d := 1; d <= 3; d++ {
		items := make([]map[string]any, 40)
		for i := range items {
			items[i] = map[string]any{"name": fmt.Sprintf("caller_%d_%02d", d, i), "path": fmt.Sprintf("pkg/f%02d.go", i), "line": i, "edge": "CALLS", "confidence": 0.9}
		}
		tiers = append(tiers, map[string]any{"depth": d, "label": "WILL BREAK", "items": items, "offset": 0, "total": 40})
	}
	res := map[string]any{"symbol": "Add", "by_depth": tiers, "counts": map[string]any{"total": 120, "by_depth": []int{40, 40, 40}},
		"epistemic": map[string]any{"completeness": "exact"}, "risk": "HIGH"}
	a := run(t, "impact", res, Request{MaxChars: 4000}, Page{}, nil)
	if a.rep.DegradedStage != "tiers_trimmed" {
		t.Fatalf("stage %s", a.rep.DegradedStage)
	}
	var kept []int
	for _, tr := range a.out["by_depth"].([]any) {
		tier := tr.(map[string]any)
		kept = append(kept, len(tier["items"].([]any)))
		if tier["total"] != float64(40) {
			t.Fatal("a tier's total dropped")
		}
	}
	if kept[0] == 0 || kept[0] >= 40 || kept[0] != kept[1] || kept[1] != kept[2] {
		t.Fatalf("tiers kept %v", kept)
	}
	if lr := a.rep.Lists["by_depth"]; lr.EachKept != kept[0] || lr.Total != 3 {
		t.Fatalf("list report %+v, want each_kept %d", lr, kept[0])
	}
	if a.out["risk"] != "HIGH" {
		t.Fatal("risk dropped")
	}
}

// A producer that adds members after Apply (WS-59e adds impact's has_more and
// next_cursor) settles the result through here. Settling must not lose the earlier
// pass's per-list accounting: a report that still names tiers_trimmed while dropping
// each_kept describes a cut the caller cannot size (WS-59e-r5-7). The expected value
// is read from the delivered page rather than from the code, so the test cannot pass by
// agreeing with it.
func TestSettleKeepsThePerListAccountingOfThePageItSettled(t *testing.T) {
	var tiers []map[string]any
	for d := 1; d <= 3; d++ {
		items := make([]map[string]any, 40)
		for i := range items {
			items[i] = map[string]any{"name": fmt.Sprintf("caller_%d_%02d", d, i), "path": fmt.Sprintf("pkg/f%02d.go", i), "line": i, "edge": "CALLS", "confidence": 0.9}
		}
		tiers = append(tiers, map[string]any{"depth": d, "label": "WILL BREAK", "items": items, "offset": 0, "total": 40})
	}
	res := map[string]any{"symbol": "Add", "by_depth": tiers, "counts": map[string]any{"total": 120, "by_depth": []int{40, 40, 40}},
		"epistemic": map[string]any{"completeness": "exact"}, "risk": "HIGH"}
	a := run(t, "impact", res, Request{MaxChars: 4000}, Page{}, nil)
	if a.rep.DegradedStage != "tiers_trimmed" {
		t.Fatalf("the fixture did not reach tiers_trimmed: %s", a.rep.DegradedStage)
	}

	spec, _ := For("impact")
	settled, err := spec.Settle(a.raw, Request{MaxChars: 4000}, Page{})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ByDepth []struct {
			Items []any `json:"items"`
		} `json:"by_depth"`
		OutputBudget report `json:"output_budget"`
	}
	if err := json.Unmarshal(settled, &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, settled)
	}
	lr := got.OutputBudget.Lists["by_depth"]
	if lr.State != "tiers_trimmed" {
		t.Fatalf("settling lost the stage: %+v", lr)
	}
	// The accounting has to describe the page the caller received, so each_kept is
	// checked against the delivered tier and not against anything the budget reports.
	if n := len(got.ByDepth[0].Items); lr.EachKept != n {
		t.Errorf("each_kept %d does not describe the %d items delivered", lr.EachKept, n)
	}
}

// C-FLOWS: affected_flows is a list of its own, so a flow-heavy impact answer still fits
// the smallest budget: the flows are trimmed nearest first and affected_flows_total keeps
// the count. Ten flows of the core's shape are about 2 KB, which no other rung can reach.
func TestImpactAffectedFlowsFitTheSmallestBudget(t *testing.T) {
	flows := make([]map[string]any, 10)
	labels := make([]string, 5)
	for i := range flows {
		label := fmt.Sprintf("HandleCheckoutRequest%02d -> ValidateCartAndReserveStock", i)
		if i < len(labels) {
			labels[i] = label
		}
		flows[i] = map[string]any{"id": i, "label": label, "class": "cross",
			"entry":         map[string]any{"name": fmt.Sprintf("HandleCheckoutRequest%02d", i), "path": fmt.Sprintf("internal/checkout/handlers/http_%02d.go", i), "line": 40 + i},
			"touched_steps": 3, "first_touch_depth": i / 4}
	}
	items := make([]map[string]any, 12)
	for i := range items {
		items[i] = map[string]any{"name": fmt.Sprintf("caller_%02d", i), "path": fmt.Sprintf("internal/checkout/f%02d.go", i), "line": i, "edge": "CALLS", "confidence": 0.9}
	}
	note := "CRITICAL from 10 affected execution flows: " + strings.Join(labels, ", ") + ", ..."
	impact := func() map[string]any {
		return map[string]any{"symbol": "ReserveStock", "risk": "CRITICAL", "risk_note": note,
			"by_depth":         []map[string]any{{"depth": 1, "label": "WILL BREAK", "items": items, "offset": 0, "total": 12}},
			"counts":           map[string]any{"total": 12, "direct": 12, "modules": 1},
			"affected_modules": []map[string]any{{"module": "internal/checkout", "count": 12}},
			"affected_flows":   flows, "affected_flows_total": 10,
			"epistemic": map[string]any{"completeness": "exact", "causes": map[string]any{}}}
	}
	a := run(t, "impact", impact(), Request{MaxChars: MinMaxChars}, Page{}, nil)
	if a.rep.OverBudget {
		t.Fatalf("a flow-heavy impact answer is over the smallest budget (stage %s): %d bytes", a.rep.DegradedStage, len(a.raw))
	}
	got, _ := a.out["affected_flows"].([]any)
	if len(got) == 0 || len(got) >= 10 || a.out["affected_flows_total"] != float64(10) || a.out["risk"] != "CRITICAL" {
		t.Fatalf("flows kept %d of 10 with the total and risk: %s", len(got), a.raw)
	}
	if first := got[0].(map[string]any); first["id"] != float64(0) {
		t.Fatalf("the nearest flow is not kept first: %v", first)
	}
	if !slices.Contains(a.rep.Stages, "flows_trimmed") {
		t.Fatalf("stages %v", a.rep.Stages)
	}

	// scope= nests the same list under affected.
	scope := map[string]any{"scope": "all", "changed_files": []map[string]any{{"path": "internal/checkout/stock.go", "change": "modified"}},
		"changed_files_total": 1, "contract_breaks": 0,
		"changed_symbols": []map[string]any{{"name": "ReserveStock", "path": "internal/checkout/stock.go", "flows": []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}}},
		"affected":        impact()}
	b := run(t, "impact", scope, Request{MaxChars: MinMaxChars}, Page{}, nil)
	if b.rep.OverBudget {
		t.Fatalf("a flow-heavy scope answer is over the smallest budget (stage %s): %d bytes", b.rep.DegradedStage, len(b.raw))
	}
	aff := b.out["affected"].(map[string]any)
	if got, _ := aff["affected_flows"].([]any); len(got) == 0 || len(got) >= 10 || aff["affected_flows_total"] != float64(10) {
		t.Fatalf("scope flows kept %d of 10: %s", len(got), b.raw)
	}
}

// C-FLOWS: at CRITICAL the risk_note names no flows bound, so epistemic.causes is the only
// place a flows_truncated:* cause says the flow count is a lower bound. signal_flags drops
// a signal's nested objects, so the impact ladder keeps the causes through it.
func TestImpactKeepsTheFlowsCausesThroughSignalFlags(t *testing.T) {
	items := make([]map[string]any, 40)
	for i := range items {
		items[i] = map[string]any{"name": fmt.Sprintf("caller_%02d", i), "path": fmt.Sprintf("internal/checkout/f%02d.go", i), "line": i, "edge": "CALLS", "confidence": 0.9}
	}
	flows := make([]map[string]any, 10)
	for i := range flows {
		flows[i] = map[string]any{"id": i, "label": fmt.Sprintf("Entry%02d", i), "class": "intra",
			"entry": map[string]any{"name": fmt.Sprintf("Entry%02d", i), "path": "internal/checkout/entry.go", "line": i}, "touched_steps": 2, "first_touch_depth": 1}
	}
	impact := map[string]any{"symbol": "ReserveStock", "risk": "CRITICAL", "risk_note": "CRITICAL from 40 direct dependents",
		"by_depth":         []map[string]any{{"depth": 1, "label": "WILL BREAK", "items": items, "offset": 0, "total": 40}},
		"counts":           map[string]any{"total": 40, "direct": 40, "modules": 1},
		"affected_modules": []map[string]any{{"module": "internal/checkout", "count": 40}},
		"affected_flows":   flows, "affected_flows_total": 12,
		"epistemic": map[string]any{"completeness": "exact", "boundaries": []string{"b1", "b2"},
			"causes": map[string]any{"flows_truncated:depth": 2, "coverage:parse_error": 1}},
		// a nested object signal_flags does drop, so the rung runs
		"coverage": map[string]any{"complete": true, "extraction": map[string]any{"tree_sitter": 40, "lexical": 2}}}
	a := run(t, "impact", impact, Request{MaxChars: MinMaxChars}, Page{}, nil)
	if !slices.Contains(a.rep.Stages, "signal_flags") {
		t.Fatalf("the answer did not reach signal_flags: stages %v", a.rep.Stages)
	}
	if c, _ := a.out["coverage"].(map[string]any); c["extraction"] != nil {
		t.Fatalf("signal_flags kept coverage.extraction: %s", a.raw)
	}
	e, _ := a.out["epistemic"].(map[string]any)
	causes, _ := e["causes"].(map[string]any)
	if causes["flows_truncated:depth"] != float64(2) {
		t.Fatalf("signal_flags dropped the flows bound: %s", a.raw)
	}
}

// TestImpactScopeTrimsNestedTiers exercises the WS-35 scope shape: its dependents
// live in affected.by_depth, a nested list of tiers, which keeps the same leading
// items per tier.
func TestImpactScopeTrimsNestedTiers(t *testing.T) {
	items := make([]map[string]any, 60)
	for i := range items {
		items[i] = map[string]any{"name": fmt.Sprintf("caller_%02d", i), "path": fmt.Sprintf("pkg/f%02d.go", i), "line": i, "edge": "CALLS"}
	}
	res := map[string]any{"scope": "all", "changed_files": []map[string]any{{"path": "pkg/a.go", "change": "modified"}}, "changed_files_total": 1,
		"changed_symbols": []map[string]any{{"name": "Add", "path": "pkg/a.go", "contract_break": true}}, "contract_breaks": 1,
		"affected": map[string]any{"risk": "HIGH", "counts": map[string]any{"total": 60},
			"by_depth": []map[string]any{{"depth": 1, "items": items, "total": 60}, {"depth": 2, "items": items, "total": 60}}}}
	a := run(t, "impact", res, Request{MaxChars: 4000}, Page{}, nil)
	if a.rep.DegradedStage != "tiers_trimmed" {
		t.Fatalf("stage %s (%v)", a.rep.DegradedStage, a.rep.Stages)
	}
	aff := a.out["affected"].(map[string]any)
	tiers := aff["by_depth"].([]any)
	n0, n1 := len(tiers[0].(map[string]any)["items"].([]any)), len(tiers[1].(map[string]any)["items"].([]any))
	if n0 == 0 || n0 >= 60 || n0 != n1 || aff["risk"] != "HIGH" {
		t.Fatalf("tiers kept %d and %d: %v", n0, n1, aff)
	}
	if a.out["contract_breaks"] != float64(1) || len(a.out["changed_symbols"].([]any)) != 1 {
		t.Fatal("changed symbols and breaks stay")
	}
	hops := make([]map[string]any, 30)
	for i := range hops {
		hops[i] = map[string]any{"edge": "CALLS", "from": map[string]any{"name": fmt.Sprintf("f%02d", i), "path": "pkg/x.go"},
			"to": map[string]any{"name": fmt.Sprintf("f%02d", i+1), "path": "pkg/y.go"}, "provenance": "scope", "confidence": 0.9}
	}
	trace := run(t, "impact", map[string]any{"found": true, "path": []string{"pkg/x.go", "pkg/y.go"}, "length": 30, "hops": hops},
		Request{MaxChars: MinMaxChars}, Page{}, nil)
	if trace.rep.DegradedStage != "hops_trimmed" || len(trace.out["path"].([]any)) != 2 {
		t.Fatalf("trace: %s %v", trace.rep.DegradedStage, trace.out)
	}
}

// TestImpactScopeKeepsSeveredCallersPastTheWalk exercises C-SEVERED.1's rung: the
// severed caller rows outlive the dependent tiers, then go to their counts while every
// changed symbol, its severed total and severed_callers_total stay.
func TestImpactScopeKeepsSeveredCallersPastTheWalk(t *testing.T) {
	callers := make([]map[string]any, 20)
	for i := range callers {
		callers[i] = map[string]any{"path": fmt.Sprintf("pkg/caller_with_a_long_path_%02d.go", i), "line": i + 1,
			"caller": fmt.Sprintf("Caller%02d", i), "caller_kind": "Function", "drop_cause": "unresolved"}
	}
	syms := make([]map[string]any, 8)
	for i := range syms {
		syms[i] = map[string]any{"name": fmt.Sprintf("Gone%d", i), "path": "pkg/a.go", "change": "removed", "contract_break": true,
			"severed_callers": map[string]any{"total": 20, "callers": callers, "provenance": "name_match"}}
	}
	items := make([]map[string]any, 40)
	for i := range items {
		items[i] = map[string]any{"name": fmt.Sprintf("dep_%02d", i), "path": fmt.Sprintf("pkg/d%02d.go", i), "line": i, "edge": "CALLS"}
	}
	res := map[string]any{"scope": "all", "changed_symbols": syms, "contract_breaks": 8, "severed_callers_total": 160,
		"affected": map[string]any{"risk": "HIGH", "by_depth": []map[string]any{{"depth": 1, "items": items, "total": 40}}}}
	a := run(t, "impact", res, Request{MaxChars: 4000}, Page{}, nil)
	if a.rep.DegradedStage != "severed_counts" {
		t.Fatalf("stage %s (%v)", a.rep.DegradedStage, a.rep.Stages)
	}
	if !slices.Contains(a.rep.Stages, "tiers_total") {
		t.Fatalf("the walk's tiers go first: %v", a.rep.Stages)
	}
	got := a.out["changed_symbols"].([]any)
	if len(got) != 8 || a.out["severed_callers_total"] != float64(160) {
		t.Fatalf("symbols or the sum lost: %v", a.out)
	}
	for _, s := range got {
		sev := s.(map[string]any)["severed_callers"].(map[string]any)
		if _, rows := sev["callers"]; rows || sev["total"] != float64(20) || sev["provenance"] != "name_match" {
			t.Fatalf("severed_callers = %v", sev)
		}
	}
}

func TestImpactChangesListsBreaksLast(t *testing.T) {
	files := make([]map[string]any, 200)
	for i := range files {
		files[i] = map[string]any{"path": fmt.Sprintf("pkg/f%03d.go", i), "change": "modified"}
	}
	syms := make([]map[string]any, 200)
	for i := range syms {
		syms[i] = map[string]any{"path": fmt.Sprintf("pkg/f%03d.go", i), "symbol": fmt.Sprintf("F%03d", i), "kind": "function",
			"change": "modified", "contract_break": i < 5}
	}
	res := map[string]any{"since": "baseline", "has_baseline": true, "changed_files": files, "changed_files_total": 200,
		"dirty_symbols": syms, "dirty_symbols_total": 200, "contract_breaks": 5}
	a := run(t, "impact", res, Request{MaxChars: 6000}, Page{}, nil)
	if a.out["contract_breaks"] != float64(5) {
		t.Fatal("contract_breaks dropped")
	}
	if _, ok := a.out["changed_files"]; ok {
		t.Fatalf("changed files must go before dirty symbols are trimmed (stage %s)", a.rep.DegradedStage)
	}
	ds := a.out["dirty_symbols"].([]any)
	for i := range 5 {
		if ds[i].(map[string]any)["contract_break"] != true {
			t.Fatal("contract breaks are listed first and kept")
		}
	}
}

// TestImpactChangesKeepsWholeFilesPastTrimmedSymbols: the files a hunk pass listed
// whole, with why, outlive the dirty symbols they explain (C-HUNKGROUND, minimax-m4 round
// 6: their rung ran first, so a dirty tree of untracked files lost every cause while
// their symbols stayed listed at granularity hunk).
func TestImpactChangesKeepsWholeFilesPastTrimmedSymbols(t *testing.T) {
	cause := "untracked: Git has no hunks for it, so every symbol is listed"
	whole := make([]map[string]any, 20)
	syms := make([]map[string]any, 0, 200)
	for i := range whole {
		path := fmt.Sprintf("pkg/new%02d.go", i)
		whole[i] = map[string]any{"path": path, "cause": cause}
		for j := range 10 {
			syms = append(syms, map[string]any{"path": path, "symbol": fmt.Sprintf("F%02d", j), "kind": "Function",
				"change": "added", "contract_break": false})
		}
	}
	res := map[string]any{"since": "working-tree", "has_baseline": true, "granularity": "hunk",
		"changed_files_total": 20, "whole_files": whole, "dirty_symbols": syms, "dirty_symbols_total": 200,
		"contract_breaks": 0}
	a := run(t, "impact", res, Request{MaxChars: 6000}, Page{}, nil)
	if !slices.Contains(a.rep.Stages, "symbols_trimmed") {
		t.Fatalf("the dirty symbols are trimmed: %v", a.rep.Stages)
	}
	if slices.Contains(a.rep.Stages, "whole_files_trimmed") {
		t.Fatalf("the whole files go only past the trimmed symbols: %v", a.rep.Stages)
	}
	if got := a.out["whole_files"].([]any); len(got) != 20 {
		t.Fatalf("whole_files = %d of 20", len(got))
	}
}

// TestExplainFirstPageCursorIsFollowable regression-tests the real ExplainCursor and
// DecodeExplainCursor (not the test's cursorAt stub) through Apply. When the first
// page (offset 0) is reduced past the "symbols" list to counts/total, no item was
// ever returned, so a next_cursor must not be signed: DecodeExplainCursor rejects any
// offset <= 0, and previously nextCursor still called Cursor(0) at that rung.
func TestExplainFirstPageCursorIsFollowable(t *testing.T) {
	q := url.Values{"path": {"pkg/a.go"}}
	cursor := workspaceops.ExplainCursor("ws", q)
	long := strings.Repeat("n", 1800)
	syms := make([]map[string]any, 5)
	for i := range syms {
		syms[i] = map[string]any{"name_path": fmt.Sprintf("Type%02d%s", i, long), "kind": "Struct", "lines": []int{i, i + 1}}
	}
	res := map[string]any{"path": "pkg/a.go", "explanation": strings.Repeat("x", 1200), "symbols": syms, "symbols_total": 5}
	var a applied
	for mc := 2000; mc >= MinMaxChars; mc -= 20 {
		a = run(t, "explain", res, Request{MaxChars: mc}, Page{Slice: true, Offset: 0, Cursor: cursor}, nil)
		if a.rep.DegradedStage == "counts" {
			break
		}
	}
	if a.rep.DegradedStage != "counts" {
		t.Fatalf("want the counts rung, got %q", a.rep.DegradedStage)
	}
	nc, _ := a.out["next_cursor"].(string)
	if nc != "" {
		if _, err := workspaceops.DecodeExplainCursor("ws", q, nc); err != nil {
			t.Fatalf("next_cursor %q is not a next_cursor of this explain call: %v", nc, err)
		}
	}
}

func TestOmitRungsNameWhatTheyRemove(t *testing.T) {
	res := map[string]any{
		"symbol":   map[string]any{"uid": "Function:a.go:F#0", "name_path": "F", "content": strings.Repeat("x", 3000)},
		"incoming": []map[string]any{{"relation": "CALLS", "path": "b.go", "line": 3, "snippet": "3: F()"}},
		"outgoing": []map[string]any{{"relation": "CALLS", "path": "c.go", "name": "G"}},
	}
	a := run(t, "explain", res, Request{MaxChars: 2000}, Page{}, nil)
	sym := a.out["symbol"].(map[string]any)
	if _, ok := sym["content"]; ok || sym["uid"] == nil {
		t.Fatalf("no_content: %v", sym)
	}
	if !slices.Contains(a.rep.Omitted, "symbol.content") || a.rep.DegradedStage != "no_content" {
		t.Fatalf("report %+v", a.rep)
	}
	spec, _ := For("explain")
	again, err := spec.Apply(a.raw, Request{MaxChars: 2000}, Page{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(a.raw) {
		t.Fatalf("re-budgeting changed omitted-member accounting\nfirst:  %s\nsecond: %s", a.raw, again)
	}
}

// H-COMPLEX: the no_contributions rung takes the breakdown and its omitted count
// together; a count of entries past a list that is gone would mislead.
func TestNoContributionsDropsTheOmittedCountWithTheList(t *testing.T) {
	var contribs []map[string]any
	for i := 0; i < 8; i++ {
		contribs = append(contribs, map[string]any{"line": 10 + i, "kind": "if", "weight": 2, "note": strings.Repeat("n", 200)})
	}
	res := map[string]any{
		"symbol":   map[string]any{"uid": "Function:a.go:F#0", "name_path": "F"},
		"incoming": []map[string]any{{"relation": "CALLS", "path": "b.go", "line": 3, "snippet": "3: F()"}},
		"complexity": map[string]any{
			"cyclomatic": 12, "cognitive": 20, "max_nesting": 3,
			"contributions": contribs, "contributions_omitted": 3,
		},
	}
	a := run(t, "explain", res, Request{MaxChars: 1200}, Page{}, nil)
	if a.rep.DegradedStage != "no_contributions" {
		t.Fatalf("report %+v", a.rep)
	}
	cx := a.out["complexity"].(map[string]any)
	if _, ok := cx["contributions"]; ok {
		t.Fatalf("contributions kept: %v", cx)
	}
	if _, ok := cx["contributions_omitted"]; ok {
		t.Fatalf("contributions_omitted outlived its list: %v", cx)
	}
	if cx["cognitive"] != float64(20) || cx["cyclomatic"] != float64(12) {
		t.Fatalf("the numbers must stay: %v", cx)
	}
}

func TestStaleReportAndNonObjects(t *testing.T) {
	r := searchResult(1, 0)
	r[ReportMember] = map[string]any{"stale": true}
	a := run(t, "search", r, Request{MaxChars: MaxMaxChars}, Page{}, nil)
	if a.out[ReportMember].(map[string]any)["stale"] != nil {
		t.Fatal("a stale report must be replaced")
	}
	spec, _ := For("search")
	for _, in := range []string{`[1,2]`, `"text"`, `null`} {
		out, err := spec.Apply([]byte(in), Request{MaxChars: MinMaxChars}, Page{}, nil)
		if err != nil || string(out) != in {
			t.Fatalf("%s: %s %v", in, out, err)
		}
	}
	if _, err := spec.Apply([]byte(`{"a":`), Request{MaxChars: MinMaxChars}, Page{}, nil); err == nil {
		t.Fatal("invalid JSON must fail")
	}
}

func TestParseRequestRejectsNeverClamps(t *testing.T) {
	search, _ := For("search")
	explain, _ := For("explain")
	cases := []struct {
		spec *Spec
		q    string
		arg  string
	}{
		{search, "max_chars=1999", "max_chars"},
		{search, "max_chars=65537", "max_chars"},
		{search, "max_chars=abc", "max_chars"},
		{search, "max_chars=2000&max_chars=3000", "max_chars"},
		{explain, "limit=0", "limit"},
		{explain, "limit=501", "limit"},
		{explain, "cursor=a&cursor=b", "cursor"},
		{explain, "symbol=Store/Capture&limit=5", "limit"},
		{explain, "uid=Function:a.go:F%230&cursor=x", "cursor"},
	}
	for _, c := range cases {
		q, _ := url.ParseQuery(c.q)
		_, aerr := c.spec.ParseRequest(q)
		if aerr == nil || aerr.Argument != c.arg {
			t.Fatalf("%s: %v", c.q, aerr)
		}
	}
	q, _ := url.ParseQuery("max_chars=2000&limit=500&cursor=x")
	req, aerr := explain.ParseRequest(q)
	if aerr != nil || req.MaxChars != 2000 || req.Limit != 500 || req.Cursor != "x" || !req.Active() {
		t.Fatalf("%+v %v", req, aerr)
	}
	req, _ = search.ParseRequest(q)
	if req.Limit != 0 || req.Cursor != "" {
		t.Fatal("search's own limit and cursor are not the budget layer's")
	}
	if slices.Contains(search.Owns(), "cursor") || !slices.Contains(explain.Owns(), "cursor") {
		t.Fatal("owned arguments")
	}
}

// Every rung names a list its ladder declares (or none, for signals and omissions),
// rung names are unique per ladder, and the documentation lists every rung.
func TestLadderTablesAreConsistent(t *testing.T) {
	for _, tool := range Tools() {
		spec, _ := For(tool)
		doc := spec.Markdown()
		if spec.Ladders[len(spec.Ladders)-1].Match != "" {
			t.Errorf("%s: the last ladder must match any result", tool)
		}
		for _, l := range spec.Ladders {
			names := map[string]bool{}
			for _, r := range l.Rungs {
				if names[r.Name] {
					t.Errorf("%s %s: rung %s twice", tool, l.Shape, r.Name)
				}
				names[r.Name] = true
				switch r.Op {
				case opSignals, opFlags, opOmit:
					if r.List != "" {
						t.Errorf("%s %s: rung %s names a list", tool, l.Shape, r.Name)
					}
				default:
					if !slices.ContainsFunc(l.Lists, func(x List) bool { return x.Member == r.List }) {
						t.Errorf("%s %s: rung %s reduces undeclared list %q", tool, l.Shape, r.Name, r.List)
					}
				}
				if r.Doc == "" || !strings.Contains(doc, "`"+r.Name+"`") {
					t.Errorf("%s %s: rung %s is undocumented", tool, l.Shape, r.Name)
				}
			}
			paged := 0
			for _, x := range l.Lists {
				if x.Paged {
					paged++
				}
			}
			if paged > 1 || (paged == 1 && !spec.Paged && tool != "search") {
				t.Errorf("%s %s: %d paged lists", tool, l.Shape, paged)
			}
		}
		if spec.DefaultMaxChars < MinMaxChars || spec.DefaultMaxChars > MaxMaxChars {
			t.Errorf("%s: default %d out of bounds", tool, spec.DefaultMaxChars)
		}
	}
}

func BenchmarkApplySearch(b *testing.B) {
	spec, _ := For("search")
	raw, _ := json.Marshal(searchResult(25, 0))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := spec.Apply(raw, Request{MaxChars: 8000}, Page{Cursor: cursorAt}, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkApplyImpactLarge(b *testing.B) {
	spec, _ := For("impact")
	impacted := make([]map[string]any, 2000)
	for i := range impacted {
		impacted[i] = map[string]any{"path": fmt.Sprintf("internal/pkg%02d/file_%04d.go", i%17, i), "distance": 1 + i/500}
	}
	raw, _ := json.Marshal(map[string]any{"symbol": "X", "impacted": impacted, "impacted_count": 2000})
	b.ReportAllocs()
	for b.Loop() {
		if _, err := spec.Apply(raw, Request{MaxChars: 8000}, Page{}, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// Settle re-fits a result a producer changed after Apply, and the report the earlier
// pass recorded has to survive it: load drops the incoming report because this pass
// rebuilds it, so a result that Apply already reduced would otherwise settle to a report
// naming no stage, no recovery handle and degraded_stage "full".
func TestSettleCarriesThePriorStagesAndRecoveryForward(t *testing.T) {
	var tiers []map[string]any
	for i := 0; i < 300; i++ {
		tiers = append(tiers, map[string]any{"depth": 1, "label": "first order", "total": 300,
			"items": []map[string]any{{"name": fmt.Sprintf("LongishSymbolName%d", i), "kind": "function"}}})
	}
	raw, _ := json.Marshal(map[string]any{"by_depth": tiers, "impacted_count": 300})
	spec, _ := For("impact")
	req := Request{MaxChars: 2000}
	out, err := spec.Apply(raw, req, Page{}, func() Recovery {
		return Recovery{URI: "xmustard://evidence/run-1", Handle: "run-1", Unavailable: ""}
	})
	if err != nil {
		t.Fatal(err)
	}
	var first struct {
		Report struct {
			Stages        []string `json:"stages"`
			DegradedStage string   `json:"degraded_stage"`
			RecoverURI    string   `json:"recover_uri"`
			RecoverHandle string   `json:"recover_handle"`
		} `json:"output_budget"`
	}
	if err := json.Unmarshal(out, &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Report.Stages) == 0 {
		t.Fatalf("Apply reduced nothing, so there is nothing to carry: %s", out)
	}

	// A producer adds its paging members, as impact's reconciliation does.
	var res map[string]json.RawMessage
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	res["has_more"] = json.RawMessage("true")
	res["next_cursor"] = json.RawMessage(`"i2.7.deadbeef"`)
	mutated, _ := json.Marshal(res)

	settled, err := spec.Settle(mutated, req, Page{})
	if err != nil {
		t.Fatal(err)
	}
	var after struct {
		Report struct {
			Stages        []string `json:"stages"`
			DegradedStage string   `json:"degraded_stage"`
			RecoverURI    string   `json:"recover_uri"`
			RecoverHandle string   `json:"recover_handle"`
		} `json:"output_budget"`
	}
	if err := json.Unmarshal(settled, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Report.Stages) != len(first.Report.Stages) {
		t.Errorf("stages %v after settling, %v before: the earlier pass's report was dropped",
			after.Report.Stages, first.Report.Stages)
	}
	if after.Report.DegradedStage != first.Report.DegradedStage {
		t.Errorf("degraded_stage %q after settling, %q before",
			after.Report.DegradedStage, first.Report.DegradedStage)
	}
	if after.Report.RecoverHandle != "run-1" || after.Report.RecoverURI != "xmustard://evidence/run-1" {
		t.Errorf("the recovery handle did not survive settling: %+v", after.Report)
	}
}

// WS-59f: an impact plan is a paged list over `edits` (rename) or `blocking_refs`
// (delete). It is detected by its own `safety` discriminator, its rows trim in order,
// the safety label and the epistemic envelope survive every rung, and a rung never
// invents a cursor the plan's own limit/cursor does not issue.
func TestPlanLadderTrimsEditsAndKeepsTheSafetyLabel(t *testing.T) {
	edits := make([]map[string]any, 200)
	for i := range edits {
		edits[i] = map[string]any{
			"path": fmt.Sprintf("pkg/f%03d.go", i%20), "old": "Store", "new": "Open",
			"range":      map[string]any{"line": i + 1, "col": 1, "end_line": i + 1, "end_col": 6},
			"provenance": "name_match", "confidence": 0.5,
			"snippet": strings.Repeat("x", 60),
		}
	}
	res := map[string]any{"target": "Store", "op": "rename", "new_name": "Open", "found": true,
		"graph": "lexical", "safe": false, "safety": "unsafe", "total": 200, "offset": 0, "edits": edits,
		"epistemic": map[string]any{"completeness": "lower_bound", "causes": map[string]any{"name_match_occurrences": 200}}}
	a := run(t, "impact", res, Request{MaxChars: 6000}, Page{}, nil)
	if a.out["safety"] != "unsafe" || a.out["safe"] != false {
		t.Fatalf("the safety label did not survive the budget: %s", a.raw)
	}
	if a.out["epistemic"] == nil {
		t.Fatalf("the epistemic envelope was dropped: %s", a.raw)
	}
	got, _ := a.out["edits"].([]any)
	if len(got) >= 200 {
		t.Fatalf("edits not trimmed: %d", len(got))
	}
	if a.rep.Lists["edits"].Total != 200 {
		t.Fatalf("the list report lost the total: %+v", a.rep.Lists["edits"])
	}

	// a delete's blocking_refs trim the same way, and its label survives
	refs := make([]map[string]any, 120)
	for i := range refs {
		refs[i] = map[string]any{"path": fmt.Sprintf("pkg/g%03d.go", i%12), "name": "run", "kind": "Function",
			"range":      map[string]any{"line": i + 1, "col": 3, "end_line": i + 1, "end_col": 9},
			"provenance": "lexical", "confidence": 0.5, "snippet": strings.Repeat("y", 60)}
	}
	del := map[string]any{"target": "Store", "op": "delete", "found": true, "graph": "lexical",
		"safe": false, "safety": "unsafe", "total": 120, "offset": 0, "blocking_refs": refs,
		"epistemic": map[string]any{"completeness": "lower_bound", "causes": map[string]any{"lexical_occurrences": 120}}}
	b := run(t, "impact", del, Request{MaxChars: 4000}, Page{}, nil)
	if b.out["safety"] != "unsafe" {
		t.Fatalf("the delete's label did not survive: %s", b.raw)
	}
	if got, _ := b.out["blocking_refs"].([]any); len(got) >= 120 {
		t.Fatalf("blocking_refs not trimmed: %d", len(got))
	}

	// the plan ladder is chosen by `safety`, not by the occurrences ladder that would
	// require `occurrences`; a plan must not fall through to the tier or occurrence one
	spec, _ := For("impact")
	for _, l := range spec.Ladders {
		if l.Shape == "plan (op)" && l.Match != "safety" {
			t.Fatalf("the plan ladder's discriminator moved: %+v", l)
		}
	}
}
