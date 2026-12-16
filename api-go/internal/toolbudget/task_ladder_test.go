// SPDX-License-Identifier: MIT
// Copyright 2026 xMustard contributors

package toolbudget

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// taskResult is a search mode=task page shaped like workspaceops.TaskAnswer: ranges
// with attached memories, a decomposition carrying frames, and the echoed query.
func taskResult(query string, ranges int) map[string]any {
	list := make([]map[string]any, ranges)
	for i := range list {
		list[i] = map[string]any{
			"kind": "symbol", "path": fmt.Sprintf("pkg/module_%d/file.py", i), "lines": []int{10, 40},
			"name": fmt.Sprintf("Class/method_%d", i), "lanes": []string{"frame"},
			"why":      fmt.Sprintf("lane=frame: `pkg/module_%d/file.py:12` (trace 0, depth %d) is in Method Class/method_%d, lines 10-40", i, i, i),
			"memories": []map[string]any{{"id": fmt.Sprintf("mem-%d", i), "title": strings.Repeat("a memory title ", 8), "status": "served"}},
		}
	}
	frames := make([]map[string]any, 16)
	for i := range frames {
		frames[i] = map[string]any{"path": fmt.Sprintf("/ci/pkg/module_%d/file.py", i), "line": 12, "format": "python",
			"trace": 0, "depth": i, "status": "resolved", "resolved": fmt.Sprintf("pkg/module_%d/file.py", i), "via": "suffix"}
	}
	return map[string]any{
		"workspace_id": "ws", "query": query,
		"decomposition": map[string]any{"identifiers": []string{"ValueError"}, "paths": []string{}, "concepts": []string{"config"},
			"frames": frames, "external_frames": 3, "tokens": []string{"ValueError", "config"}},
		"ranges": list, "total": ranges, "omitted": 0, "degradations": []string{"frame lane: one degradation"},
		"generated_at": "t",
	}
}

// C-FRAMES.1: the task ladder's first rung omits the echoed query. A pasted traceback
// (mode=task accepts 16 KiB) cannot fit the 8000-char default otherwise, and without
// this rung every range would be trimmed away before the query. Walking a task page down
// from its full size, no_query is the first stage reached, before no_memories; the
// stage never moves back; every later stage has also dropped the query; and the ranges
// survive past it. A page that fits keeps its query. The order holds for a task page
// without a frame too: its query goes before its memories.
func TestTaskLadderOmitsTheEchoedQueryFirst(t *testing.T) {
	ladder := taskLadder()
	rungs := ladder.Rungs
	if rungs[0].Name != "no_query" || rungs[1].Name != "no_memories" {
		t.Fatalf("the task ladder starts no_query, no_memories: %v", rungs[:2])
	}
	for _, query := range []string{strings.Repeat("  File \"/ci/pkg/x.py\", line 3, in f\n", 400), "where does the config load fail"} {
		r := taskResult(query, 8)
		full := run(t, "search", r, Request{MaxChars: MaxMaxChars}, Page{}, nil)
		if full.rep.DegradedStage != "full" || full.out["query"] != query {
			t.Fatalf("a page that fits keeps its query whole (stage %s)", full.rep.DegradedStage)
		}
		var order []string
		last := -1
		for mc := len(full.raw); mc >= MinMaxChars; mc -= 50 {
			a := run(t, "search", r, Request{MaxChars: mc}, Page{}, nil)
			stage := a.rep.DegradedStage
			idx := slices.IndexFunc(rungs, func(x Rung) bool { return x.Name == stage })
			if stage != "full" && idx < 0 {
				t.Fatalf("unknown stage %q", stage)
			}
			if idx < last {
				t.Fatalf("stage moved back from %s to %s at max_chars=%d", rungs[last].Name, stage, mc)
			}
			last = max(last, idx)
			if len(order) == 0 || order[len(order)-1] != stage {
				order = append(order, stage)
			}
			_, echoed := a.out["query"]
			if stage == "full" && !echoed {
				t.Fatalf("max_chars=%d: a full page keeps its query", mc)
			}
			if stage != "full" && echoed {
				t.Fatalf("max_chars=%d: stage %s still echoes the query", mc, stage)
			}
			if stage == "no_query" {
				if !slices.Contains(a.rep.Omitted, "query") {
					t.Fatalf("no_query names what it removed: %+v", a.rep)
				}
				if rs, _ := a.out["ranges"].([]any); len(rs) != 8 {
					t.Fatalf("no_query keeps every range: %d", len(rs))
				}
				if rs := a.out["ranges"].([]any); rs[0].(map[string]any)["memories"] == nil {
					t.Fatalf("no_query keeps the memories: %v", rs[0])
				}
			}
		}
		// a pasted traceback alone is what overflows: dropping it is enough at once, so
		// no_query is a stage of its own; a short query may be dropped on the way to a
		// later rung, which the echoed-query check above covers
		if long := len(query) > 8000; long && (len(order) < 3 || order[0] != "full" || order[1] != "no_query") {
			t.Fatalf("query of %d bytes: the first rung reached is no_query: %v", len(query), order)
		}
		if !slices.Contains(order, "no_memories") && !slices.Contains(order, "trimmed") {
			t.Fatalf("query of %d bytes: the walk reaches the range rungs: %v", len(query), order)
		}
	}
}
