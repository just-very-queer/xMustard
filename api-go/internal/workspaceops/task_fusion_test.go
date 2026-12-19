// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// C-FRAMES.2 (b): search mode=task's lanes fuse by reciprocal rank (K=60).

// useTaskRankedLanesOff answers the concept, edit-location and neighbour lanes with
// nothing for one test, so a page's order is the stubbed lanes' alone.
func useTaskRankedLanesOff(t *testing.T) {
	t.Helper()
	useTaskConceptStub(t, nil)
	useTaskNeighbourStub(t, nil)
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return &EditLocationResult{Candidates: []EditLocationCandidate{}, Completeness: "exact", Causes: []string{}}, nil, nil
	})
}

// useTaskConceptStub answers the concept lane with ranges for one test.
func useTaskConceptStub(t *testing.T, ranges []TaskRange) {
	t.Helper()
	orig := taskConceptLane
	t.Cleanup(func() { taskConceptLane = orig })
	taskConceptLane = func(context.Context, string, string, []string, string, int) ([]TaskRange, error) {
		return ranges, nil
	}
}

func sym(lane, path, name string, lo, hi int) TaskRange {
	return TaskRange{Kind: "symbol", Path: path, Name: name, Lines: []int{lo, hi}, Lanes: []string{lane}, Why: "lane=" + lane + ": " + name}
}

func fusedNames(ranges []TaskRange) []string {
	out := make([]string, len(ranges))
	for i, r := range ranges {
		out[i] = r.Name
	}
	return out
}

// The named ranges keep their floor; behind them a range two lanes agree on outranks
// every range one lane found; ranks follow 1/(60+rank); a tie goes to the lane order.
func TestFuseTaskLanesRanksByReciprocalRank(t *testing.T) {
	lanes := map[string][]TaskRange{
		laneConcept: {sym(laneConcept, "a.go", "A", 1, 5), sym(laneConcept, "b.go", "B", 1, 5), sym(laneConcept, "c.go", "C", 1, 5)},
		laneEditLoc: {sym(laneEditLoc, "d.go", "D", 1, 5), sym(laneEditLoc, "c.go", "C", 1, 5)},
		laneIdentifier: {sym(laneIdentifier, "x.go", "X", 1, 5), sym(laneIdentifier, "y.go", "Y", 1, 5),
			sym(laneIdentifier, "z.go", "Z", 1, 5)},
	}
	got := fuseTaskLanes(lanes)
	// The named identifiers first, in their order (each ranks 1). Then C: 1/63 (concept
	// 3rd) + 1/62 (editloc 2nd) beats every single-lane 1/61; then the 1/61 tie in lane
	// order, concept's A before editloc's D; then concept's B at 1/62.
	want := []string{"X", "Y", "Z", "C", "A", "D", "B"}
	if !slices.Equal(fusedNames(got), want) {
		t.Fatalf("fused order %v, want %v", fusedNames(got), want)
	}
	c := got[3]
	if !slices.Equal(c.Lanes, []string{laneConcept, laneEditLoc}) || c.Why != "lane=concept: C; also lane=editloc" {
		t.Fatalf("a merged range lists both lanes and keeps the first's why, naming the other: %+v", c)
	}
}

// The fusion is a pure function of its lanes: the same lanes give the same page every
// time, whatever order the map is built in.
func TestFuseTaskLanesIsDeterministic(t *testing.T) {
	build := func(order []string) map[string][]TaskRange {
		m := map[string][]TaskRange{}
		for _, lane := range order {
			for i := range 4 {
				m[lane] = append(m[lane], sym(lane, fmt.Sprintf("%s%d.go", lane[:1], i%3), fmt.Sprintf("S%d", i%3), 1, 9))
			}
		}
		return m
	}
	first := fuseTaskLanes(build(taskLaneOrder))
	for range 20 {
		reversed := slices.Clone(taskLaneOrder)
		slices.Reverse(reversed)
		again := fuseTaskLanes(build(reversed))
		if fmt.Sprint(again) != fmt.Sprint(first) {
			t.Fatalf("the fusion moved:\n%v\n%v", first, again)
		}
	}
}

// One range is recognised across lanes: by UID when both carry one, by kind, path and
// first line otherwise, and a symbol placed on one line inside a declaration of the same
// name (a neighbour) is that declaration; a lane naming one range twice counts it once.
func TestFuseTaskLanesMergesOneRangeAcrossLanes(t *testing.T) {
	a := sym(laneIdentifier, "s.go", "Store/Load", 10, 30)
	a.uid = "u1"
	sameUID := sym(laneConcept, "s.go", "Load", 12, 30)
	sameUID.uid = "u1"
	otherUID := sym(laneConcept, "s.go", "Load", 10, 30)
	otherUID.uid = "u2"
	edit := sym(laneEditLoc, "s.go", "Store/Load", 10, 30)
	edit.note = "lane=editloc (score 90)"
	inside := sym(laneEditLoc, "s.go", "Load", 18, 18)
	file := TaskRange{Kind: "file", Path: "s.go", Lines: []int{10, 10}, Lanes: []string{laneFrame}, Why: "lane=frame: file"}
	got := fuseTaskLanes(map[string][]TaskRange{
		laneFrame:      {file},
		laneIdentifier: {a},
		laneConcept:    {sameUID, otherUID, sameUID},
		laneEditLoc:    {edit},
	})
	if len(got) != 3 {
		t.Fatalf("the file line, the UID u1 declaration and the u2 one: %+v", got)
	}
	var load TaskRange
	for _, r := range got {
		if r.uid == "u1" {
			load = r
		}
	}
	if !slices.Equal(load.Lanes, []string{laneIdentifier, laneConcept, laneEditLoc}) ||
		!strings.HasSuffix(load.Why, "; also lane=concept; also lane=editloc (score 90)") {
		t.Fatalf("u1 is one range from three lanes, counted once per lane: %+v", load)
	}
	if !taskSameRange(&edit, &inside) || taskSameRange(&inside, &TaskRange{Kind: "symbol", Path: "s.go", Name: "Save", Lines: []int{18, 18}}) {
		t.Fatal("a line inside a declaration of the same final name is that declaration, and only then")
	}
	if taskSameRange(&file, &edit) {
		t.Fatal("a file line and a symbol are different ranges")
	}
}

// In the task answer two lanes agreeing on a symbol lift it above the identifier the
// task names first: the editloc lane and the identifier lane both find TokenBucket/Allow,
// so it leads, though the task names the type first.
func TestTaskSearchFusesTheLanes(t *testing.T) {
	dataDir, ws, _, _ := historyRepo(t)
	useTaskSymbolStub(t, map[string]taskSymbolAnswer{
		"TokenBucket": {UID: "t", Path: "ratelimit/bucket.go", Line: 5, Lines: []int{5, 9}, NamePath: "TokenBucket", Name: "TokenBucket", Kind: "Struct"},
		"Allow":       {UID: "a", Path: "ratelimit/bucket.go", Line: 12, Lines: []int{11, 19}, NamePath: "TokenBucket/Allow", Name: "Allow", Kind: "Method"},
	})
	useTaskConceptStub(t, nil)
	useTaskNeighbourStub(t, nil)
	useTaskEditLocStub(t, func(string, int) (*EditLocationResult, []string, error) {
		return editLocAnswer(
			EditLocationCandidate{Path: "ratelimit/bucket.go", Symbol: strPtr("TokenBucket.Allow"), LineSpan: [2]int{11, 19}, Score: 95, Reasons: []string{"r"}, Granularity: "symbol"},
			EditLocationCandidate{Path: "ratelimit/refill.go", Symbol: strPtr("refill"), LineSpan: [2]int{3, 8}, Score: 40, Reasons: []string{"r"}, Granularity: "symbol"},
		), nil, nil
	})
	ans, err := TaskSearch(context.Background(), dataDir, ws, "TokenBucket Allow consumes a token on an empty bucket", 5, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := fusedNames(ans.Ranges); !slices.Equal(got, []string{"TokenBucket/Allow", "TokenBucket", "refill"}) {
		t.Fatalf("the range two lanes found leads, then the named type, then the editloc-only range: %v", got)
	}
	first := ans.Ranges[0]
	if !slices.Equal(first.Lanes, []string{laneIdentifier, laneEditLoc}) || !strings.Contains(first.Why, "; also lane=editloc (score 95)") {
		t.Fatalf("the merged range keeps the identifier's why and names the editloc score: %+v", first)
	}
	if ans.Total != 3 || ans.Omitted != 0 {
		t.Fatalf("three fused ranges: total %d omitted %d", ans.Total, ans.Omitted)
	}
	// a page of one keeps the fused leader and counts the rest
	ans, err = TaskSearch(context.Background(), dataDir, ws, "TokenBucket Allow consumes a token on an empty bucket", 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Ranges) != 1 || ans.Ranges[0].Name != "TokenBucket/Allow" || ans.Omitted != 2 {
		t.Fatalf("limit 1 keeps the leader and omits two: %+v (omitted %d)", ans.Ranges, ans.Omitted)
	}
}

// A trace's innermost repository frame keeps the top of the page even when two other
// lanes agree on an outer frame; the outer frames fuse like any other range.
func TestFuseTaskLanesKeepsTheInnermostFrameFirst(t *testing.T) {
	inner := sym(laneFrame, "app/store.py", "Store/load", 8, 12)
	inner.pinned = true
	outer := sym(laneFrame, "app/cli.py", "run", 4, 5)
	got := fuseTaskLanes(map[string][]TaskRange{
		laneFrame:   {inner, outer},
		laneConcept: {sym(laneConcept, "app/cli.py", "run", 4, 5), sym(laneConcept, "app/x.py", "X", 1, 2)},
		laneEditLoc: {sym(laneEditLoc, "app/cli.py", "run", 4, 5)},
	})
	if names := fusedNames(got); !slices.Equal(names, []string{"Store/load", "run", "X"}) {
		t.Fatalf("the innermost frame leads, then the outer frame three lanes found: %v", names)
	}
	if !slices.Equal(got[1].Lanes, []string{laneFrame, laneConcept, laneEditLoc}) {
		t.Fatalf("the outer frame lists the three lanes: %+v", got[1])
	}
}

// The named floor: ranges the identifier or path lane produced fill the page ahead of a
// range the concept and edit-location lanes agree on (2/70 at worst, above a single
// lane's 1/61), and among themselves a named range a ranked lane also found rises.
func TestFuseTaskLanesKeepsTheNamedRangesAhead(t *testing.T) {
	got := fuseTaskLanes(map[string][]TaskRange{
		laneIdentifier: {sym(laneIdentifier, "one.go", "One", 1, 5), sym(laneIdentifier, "extra.go", "Extra", 1, 5)},
		lanePath:       {{Kind: "file", Path: "cfg.yaml", Lines: []int{1, 1}, Lanes: []string{lanePath}, Why: "lane=path: cfg.yaml"}},
		laneConcept:    {sym(laneConcept, "retry.go", "RetryLoop", 1, 9), sym(laneConcept, "extra.go", "Extra", 1, 5)},
		laneEditLoc:    {sym(laneEditLoc, "retry.go", "RetryLoop", 1, 9)},
	})
	if names := fusedNames(got); !slices.Equal(names, []string{"Extra", "One", "", "RetryLoop"}) {
		t.Fatalf("the named ranges (Extra, which the concept lane also found, first), the path's file, then the agreed range: %v", names)
	}
}

// Pinned frames keep the frame lane's order among themselves: trace 1's innermost frame
// leads though the concept and edit-location lanes both also found trace 2's.
func TestFuseTaskLanesKeepsPinnedFramesInFrameOrder(t *testing.T) {
	first := sym(laneFrame, "app/store.py", "Store/load", 8, 12)
	first.pinned = true
	second := sym(laneFrame, "app/cache.py", "Cache/get", 3, 6)
	second.pinned = true
	got := fuseTaskLanes(map[string][]TaskRange{
		laneFrame:   {first, second},
		laneConcept: {sym(laneConcept, "app/cache.py", "Cache/get", 3, 6)},
		laneEditLoc: {sym(laneEditLoc, "app/cache.py", "Cache/get", 3, 6)},
	})
	if names := fusedNames(got); !slices.Equal(names, []string{"Store/load", "Cache/get"}) {
		t.Fatalf("the innermost frames in trace order: %v", names)
	}
}

// A container and a member that shares its name stay two ranges though the container's
// lines hold the member's: the task names the Java class Store (identifier lane, with a
// UID) and a traceback's innermost frame resolves into its constructor Store/Store
// (frame lane, no UID). A constructor the concept lane names by its bare name on the
// frame's own lines is still the frame's range.
func TestFuseTaskLanesKeepsAClassApartFromItsConstructor(t *testing.T) {
	ctor := sym(laneFrame, "src/Store.java", "Store/Store", 5, 10)
	ctor.pinned = true
	class := sym(laneIdentifier, "src/Store.java", "Store", 1, 50)
	class.uid = "u-class"
	conceptCtor := sym(laneConcept, "src/Store.java", "Store", 5, 10)
	conceptCtor.uid = "u-ctor"
	got := fuseTaskLanes(map[string][]TaskRange{
		laneFrame:      {ctor},
		laneIdentifier: {class},
		laneConcept:    {conceptCtor},
	})
	if names := fusedNames(got); !slices.Equal(names, []string{"Store/Store", "Store"}) {
		t.Fatalf("the constructor frame, then the class the task names: %v (%+v)", names, got)
	}
	if !slices.Equal(got[0].Lanes, []string{laneFrame, laneConcept}) || !slices.Equal(got[1].Lanes, []string{laneIdentifier}) {
		t.Fatalf("the concept lane's constructor joins the frame; the class stays its own: %+v", got)
	}
	if !taskNameNests("Store", "Store/Store") || !taskNameNests("a.B", "a.B.c") || taskNameNests("Store", "Storage") ||
		taskNameNests("load", "Store/load") || taskNameNests("Store/load", "Store/load") {
		t.Fatal("taskNameNests")
	}
}
