// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// C-FRAMES.2 (a): the edit-location lane of search mode=task.

// useTaskEditLocStub replaces the edit-location lane's core read for one test; answer
// gets the text and the page size the lane asked for.
func useTaskEditLocStub(t *testing.T, answer func(text string, limit int) (*EditLocationResult, []string, error)) {
	t.Helper()
	orig := taskEditLocations
	t.Cleanup(func() { taskEditLocations = orig })
	taskEditLocations = func(_ context.Context, _, _, text string, limit int) (*EditLocationResult, []string, error) {
		return answer(text, limit)
	}
}

// editLocAnswer is a lower-bound stage answer over the given candidates.
func editLocAnswer(cands ...EditLocationCandidate) *EditLocationResult {
	return &EditLocationResult{
		Candidates: cands, Total: len(cands), Completeness: "lower_bound",
		Causes: []string{"the candidate list was cut at the page"}, QueryTerms: []string{},
	}
}

// The lane answers the stage's candidates in its order: a declaration as a symbol range
// over its lines with the slash name path, a gap chunk as a file range, each why keeping
// the stage's score and reasons; a lower-bound answer names its causes once.
func TestTaskEditLocLaneKeepsTheStagesEvidence(t *testing.T) {
	var asked []int
	useTaskEditLocStub(t, func(text string, limit int) (*EditLocationResult, []string, error) {
		asked = append(asked, limit)
		if text != "the bucket allows an empty take" {
			t.Errorf("the lane must send the task's own wording, got %q", text)
		}
		return editLocAnswer(
			EditLocationCandidate{Path: "ratelimit/bucket.go", Symbol: strPtr("TokenBucket.Allow"), Kind: strPtr("Method"),
				LineSpan: [2]int{12, 19}, Score: 95, Reasons: []string{"the symbol name matches 1 query term(s)", "the path matches 1 query term(s)"}, Granularity: "symbol"},
			EditLocationCandidate{Path: "README.md", LineSpan: [2]int{3, 9}, Score: 40,
				Reasons: []string{"the region's text matches a query term", "no indexed declaration covers this region"}, Granularity: "chunk"},
		), []string{"core says so"}, nil
	})
	all := func(string) bool { return true }
	ranges, degr := taskEditLocLane(context.Background(), "/repo", "ws", "  the bucket allows an empty take ", 5, "", all)
	if len(asked) != 1 || asked[0] != 5 {
		t.Fatalf("without a glob the lane asks for its page (5), asked %v", asked)
	}
	if len(ranges) != 2 {
		t.Fatalf("two candidates, two ranges: %+v", ranges)
	}
	sym := ranges[0]
	if sym.Kind != "symbol" || sym.Name != "TokenBucket/Allow" || !slices.Equal(sym.Lines, []int{12, 19}) || !slices.Equal(sym.Lanes, []string{"editloc"}) {
		t.Fatalf("a declaration is a symbol range over its lines with the slash name path: %+v", sym)
	}
	for _, want := range []string{"lane=editloc:", "Method TokenBucket/Allow, lines 12-19", "scores 95", "the symbol name matches 1 query term(s); the path matches 1 query term(s)", "(lower_bound)"} {
		if !strings.Contains(sym.Why, want) {
			t.Errorf("the why must keep %q: %q", want, sym.Why)
		}
	}
	chunk := ranges[1]
	if chunk.Kind != "file" || chunk.Name != "" || !slices.Equal(chunk.Lines, []int{3, 9}) || !strings.Contains(chunk.Why, "no indexed declaration covers this region") {
		t.Fatalf("a gap chunk is a file range over its lines: %+v", chunk)
	}
	if !slices.Contains(degr, "editloc lane: core says so") ||
		!slices.Contains(degr, "editloc lane: the edit-location answer is a lower bound: the candidate list was cut at the page") {
		t.Fatalf("the core's degradations and the lower bound's causes must be named once: %q", degr)
	}
}

// An exact answer marks no range lower_bound and names no causes; under path_glob the
// lane reads the stage's whole page and keeps only what the glob admits, up to its page;
// a failed read is a degradation, not an error.
func TestTaskEditLocLaneScopesAndReportsFailure(t *testing.T) {
	var asked []int
	useTaskEditLocStub(t, func(_ string, limit int) (*EditLocationResult, []string, error) {
		asked = append(asked, limit)
		res := editLocAnswer(
			EditLocationCandidate{Path: "docs/a.md", LineSpan: [2]int{1, 2}, Score: 80, Reasons: []string{"r"}, Granularity: "chunk"},
			EditLocationCandidate{Path: "src/a.go", Symbol: strPtr("A"), LineSpan: [2]int{3, 4}, Score: 70, Reasons: []string{"r"}, Granularity: "symbol"},
			EditLocationCandidate{Path: "src/b.go", Symbol: strPtr("B"), LineSpan: [2]int{5, 6}, Score: 60, Reasons: []string{"r"}, Granularity: "symbol"},
		)
		res.Completeness, res.Causes = "exact", []string{}
		return res, nil, nil
	})
	ranges, degr := taskEditLocLane(context.Background(), "/repo", "ws", "task", 1, "src/**", taskPathAdmitter("src/**"))
	if len(asked) != 1 || asked[0] != EditLocationCandidates {
		t.Fatalf("under a glob the lane reads the stage's whole page, asked %v", asked)
	}
	if len(ranges) != 1 || ranges[0].Path != "src/a.go" || strings.Contains(ranges[0].Why, "lower_bound") {
		t.Fatalf("the glob keeps src/a.go only, up to the page, not lower_bound: %+v", ranges)
	}
	// the glob admitted two candidates and the page of one listed the first: the lane
	// names the one it dropped, and an exact answer names nothing else
	if !slices.Equal(degr, []string{"editloc lane: path_glob admitted 2 of the 3 candidates the stage listed; the lane lists the first 1"}) {
		t.Fatalf("an exact answer names only the admitted candidates past the lane's page: %q", degr)
	}
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return nil, nil, errors.New("core exited 1")
	})
	ranges, degr = taskEditLocLane(context.Background(), "/repo", "ws", "task", 5, "", taskPathAdmitter(""))
	if len(ranges) != 0 || !slices.Contains(degr, "editloc lane unavailable: core exited 1") {
		t.Fatalf("a failed read is named, not fatal: %+v %q", ranges, degr)
	}
}

// In the task answer the lane runs next to the concept lane: its new ranges join the
// page, and a candidate repeating another lane's range does not take a second slot (since
// the fusion, it merges into that range).
func TestTaskSearchEditLocLaneFillsThePage(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"One": {Path: "src/lib.go", Line: 3, Lines: []int{3, 3}, NamePath: "One", Name: "One", Kind: "function"},
	})
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return editLocAnswer(
			EditLocationCandidate{Path: "src/lib.go", Symbol: strPtr("One"), LineSpan: [2]int{3, 3}, Score: 90, Reasons: []string{"r"}, Granularity: "symbol"},
			EditLocationCandidate{Path: "src/extra.go", Symbol: strPtr("Extra"), LineSpan: [2]int{3, 3}, Score: 50, Reasons: []string{"r"}, Granularity: "symbol"},
		), nil, nil
	})
	ans, err := TaskSearch(context.Background(), dataDir, ws, "One", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var lanes []string
	for _, r := range ans.Ranges {
		lanes = append(lanes, r.Path+":"+strings.Join(r.Lanes, "+"))
	}
	if len(ans.Ranges) != 2 || ans.Ranges[0].Path != "src/lib.go" || !slices.Contains(ans.Ranges[0].Lanes, "identifier") ||
		ans.Ranges[1].Path != "src/extra.go" || !slices.Contains(ans.Ranges[1].Lanes, "editloc") {
		t.Fatalf("the identifier's range first, then the editloc lane's new range, once each: %q", lanes)
	}
}

// An edit-location candidate carries its declaration's UID from the core into the lane's
// range, so the fusion keeps a constructor `Store/Store` the stage ranked apart from the
// class `Store` the identifier lane named, though one's lines hold the other's and their
// last name segments agree; the UID never enters the context packet's block.
func TestTaskEditLocRangeCarriesTheDeclarationUID(t *testing.T) {
	fakeNavCore(t, `{"candidates":[{"path":"src/Store.java","symbol":"Store.Store","kind":"Constructor",`+
		`"line_span":[5,10],"score":90,"reasons":["r"],"granularity":"symbol","uid":"u-ctor"}],`+
		`"total":1,"candidates_truncated":false,"completeness":"exact","causes":[],"query_terms":["store"]}`)
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	res, _, err := predictEditLocationsAt(context.Background(), "/repo", "ws", codeIndexRead{}, "store", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].uid != "u-ctor" {
		t.Fatalf("the candidate keeps the core's UID: %+v", res.Candidates)
	}
	if raw, _ := json.Marshal(res); strings.Contains(string(raw), "u-ctor") {
		t.Fatalf("the edit_locations block carries no UID: %s", raw)
	}
	ctor := taskEditLocRange(res.Candidates[0], false)
	if ctor.uid != "u-ctor" {
		t.Fatalf("the lane's range carries the UID: %+v", ctor)
	}
	class := TaskRange{Kind: "symbol", Path: "src/Store.java", Name: "Store", Lines: []int{1, 50}, Lanes: []string{laneIdentifier}, Why: "lane=identifier: Store", uid: "u-class"}
	got := fuseTaskLanes(map[string][]TaskRange{laneIdentifier: {class}, laneEditLoc: {ctor}})
	if names := fusedNames(got); !slices.Equal(names, []string{"Store", "Store/Store"}) {
		t.Fatalf("the class and its constructor are two ranges: %v", names)
	}
}
