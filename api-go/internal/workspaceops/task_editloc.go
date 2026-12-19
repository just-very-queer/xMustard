// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package workspaceops

// The edit-location lane of `search mode=task` (C-FRAMES.2). The task's own wording goes
// to the core's issue-to-edit-location stage (`symbolgraph edit-location`, WS-N18), the
// same model-free ranking the context packet's opt-in `edit_locations` block reads, and
// its candidates answer as ranges beside the concept lane's: a candidate an indexed
// declaration owns is a symbol range over the declaration's lines, any other a file
// range over its chunk's lines. Each range keeps the stage's own evidence in its why (its
// integer score and reasons), and an answer the stage marks `lower_bound` names its
// causes once in the page's degradations, so a range never reads as a proven location.
//
// The stage reads only the code index (one BM25 pool of about 60 chunks), so the lane
// costs one core read per task search. It asks for the lane's own page (TaskMaxRanges),
// so a `lower_bound` cause that more candidates exist names that page. It takes no
// path_glob of its own: under a glob it asks for the stage's whole page (the core's
// cap), keeps the candidates the glob admits, and names the admitted candidates past the
// lane's page in a degradation of its own. A candidate carries its declaration's UID, so
// the fusion meets another lane's read of the same declaration by identity.

import (
	"context"
	"fmt"
	"strings"
)

// taskEditLocations is the edit-location lane's core read: the stage's normalised answer
// for text, at most limit candidates, and the core's own degradations. Tests replace it.
var taskEditLocations = func(ctx context.Context, root, workspaceID, text string, limit int) (*EditLocationResult, []string, error) {
	return predictEditLocationsAt(ctx, root, workspaceID, taskEnsureCodeIndex(ctx, root), text, limit)
}

// taskEditLocLane answers the edit-location lane: at most limit ranges, in the stage's
// rank order, each admitted by path_glob, and the degradations the lane met.
func taskEditLocLane(ctx context.Context, root, workspaceID, task string, limit int, pathGlob string, admit func(string) bool) ([]TaskRange, []string) {
	text := strings.TrimSpace(task)
	if text == "" || limit <= 0 {
		return nil, nil
	}
	want := limit
	if pathGlob != "" {
		// the stage has no path filter: read its whole page and keep what the glob admits
		want = EditLocationCandidates
	}
	res, coreDegr, err := taskEditLocations(ctx, root, workspaceID, text, want)
	if err != nil {
		return nil, []string{"editloc lane unavailable: " + err.Error()}
	}
	var degr []string
	for _, d := range coreDegr {
		degr = append(degr, "editloc lane: "+d)
	}
	lowerBound := res.Completeness != "exact"
	var out []TaskRange
	admitted := 0
	for _, c := range res.Candidates {
		if !admit(c.Path) {
			continue
		}
		admitted++
		if len(out) < limit {
			out = append(out, taskEditLocRange(c, lowerBound))
		}
	}
	if lowerBound && len(res.Causes) > 0 {
		degr = append(degr, "editloc lane: the edit-location answer is a lower bound: "+strings.Join(res.Causes, "; "))
	}
	if admitted > len(out) {
		degr = append(degr, fmt.Sprintf("editloc lane: path_glob admitted %d of the %d candidates the stage listed; the lane lists the first %d",
			admitted, len(res.Candidates), len(out)))
	}
	return out, degr
}

// taskEditLocRange is one edit-location candidate as a task range. The stage names a
// declaration by its dotted qualified name; the range carries the slash name path every
// other lane answers with.
func taskEditLocRange(c EditLocationCandidate, lowerBound bool) TaskRange {
	r := TaskRange{
		Kind:  "file",
		Path:  c.Path,
		Lines: []int{c.LineSpan[0], c.LineSpan[1]},
		Lanes: []string{"editloc"},
		uid:   c.uid,
	}
	where := fmt.Sprintf("a region of %s, lines %d-%d", c.Path, c.LineSpan[0], c.LineSpan[1])
	if c.Granularity == "symbol" && c.Symbol != nil && *c.Symbol != "" {
		r.Kind = "symbol"
		r.Name = strings.ReplaceAll(*c.Symbol, ".", "/")
		kind := "symbol"
		if c.Kind != nil && *c.Kind != "" {
			kind = *c.Kind
		}
		where = fmt.Sprintf("%s %s, lines %d-%d", kind, r.Name, c.LineSpan[0], c.LineSpan[1])
	}
	why := fmt.Sprintf("lane=editloc: %s scores %d: %s", where, c.Score, strings.Join(c.Reasons, "; "))
	if lowerBound {
		why += " (lower_bound)"
	}
	r.Why = why
	// merged into another lane's range, the why still carries the stage's score
	r.note = fmt.Sprintf("lane=editloc (score %d)", c.Score)
	return r
}
