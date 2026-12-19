package mcpserver

import (
	"fmt"
	"strings"
	"testing"

	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/workspaceops"
)

// search's paging and path filter (WS-18) travel as query parameters; a cursor over
// its length cap is rejected before any call.
func TestSearchForwardsCursorAndPathGlob(t *testing.T) {
	api := &fakeAPI{}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	res, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "retry", "cursor": "czEuMy5hYmM", "path_glob": "**/*.go"})
	if rerr != nil || res["isError"] == true {
		t.Fatalf("search refused: %v %v", rerr, res)
	}
	if p := api.lastTool(t).Path; p != "/api/workspaces/ws/search?q=retry&cursor=czEuMy5hYmM&path_glob=%2A%2A%2F%2A.go&max_chars=8000" {
		t.Fatalf("search forwarded %q", p)
	}
	if msg, _ := argErr(t, s, "search", map[string]any{"workspace_id": "ws", "q": "retry", "cursor": strings.Repeat("A", 65)}); !strings.Contains(msg, "at most 64") {
		t.Fatalf("over-long cursor: %q", msg)
	}
}

// The vector metric (WS-N9) is an Advanced search argument: validated against the closed
// enum on tools/call and forwarded as metric=, so an MCP search can name one at all (the
// tools/list lean schema pays nothing for it).
func TestSearchForwardsTheVectorMetric(t *testing.T) {
	api := &fakeAPI{}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	res, rerr := call(t, s, "search", map[string]any{"workspace_id": "ws", "q": "retry", "metric": "dot"})
	if rerr != nil || res["isError"] == true {
		t.Fatalf("search metric=dot refused: %v %v", rerr, res)
	}
	if p := api.lastTool(t).Path; !strings.Contains(p, "&metric=dot&") && !strings.HasSuffix(p, "&metric=dot") {
		t.Fatalf("search forwarded %q, want metric=dot", p)
	}
	// a value outside the closed set is refused, naming the accepted ones
	if msg, _ := argErr(t, s, "search", map[string]any{"workspace_id": "ws", "q": "retry", "metric": "manhattan"}); !strings.Contains(msg, "cosine") {
		t.Fatalf("an unknown metric must name the closed set: %q", msg)
	}
}

// recall's typed filters (WS-N9) are an Advanced argument: they are validated and sent as
// ONE query parameter per filter, so each keeps its own comma-separated value list.
func TestRecallForwardsTypedFiltersAsRepeatedParameters(t *testing.T) {
	api := &fakeAPI{}
	s := newSession(t, api, Options{}, nil, LatestProtocolVersion)
	res, rerr := call(t, s, "recall", map[string]any{
		"workspace_id": "ws",
		"filter":       "kind:eq:decision;tag:in:security,perf",
	})
	if rerr != nil || res["isError"] == true {
		t.Fatalf("recall with filters refused: %v %v", rerr, res)
	}
	p := api.lastTool(t).Path
	// two repeated filter= pairs, the second's internal comma preserved
	if strings.Count(p, "filter=") != 2 {
		t.Fatalf("recall must send one filter= per filter: %q", p)
	}
	for _, want := range []string{"filter=kind%3Aeq%3Adecision", "filter=tag%3Ain%3Asecurity%2Cperf"} {
		if !strings.Contains(p, want) {
			t.Fatalf("recall missing %q in %q", want, p)
		}
	}
}

// C-FRAMES.1: the docs resource documents the frame lane and the bounds the code
// enforces, so the doc cannot drift from the parser's caps or the query bound.
func TestTaskSearchDocDocumentsTheFrameLane(t *testing.T) {
	for _, want := range []string{"`frame`", "`lane=frame:`", "`decomposition.frames`", "`decomposition.external_frames`", "`ambiguous`", "`lower_bound`", "`via` is `class`",
		fmt.Sprintf("at most %d KiB", workspaceops.TaskMaxQueryBytes>>10), fmt.Sprintf("(at most %d)", evidence.MaxFrames)} {
		if !strings.Contains(taskSearchDoc, want) {
			t.Errorf("taskSearchDoc must state %q", want)
		}
	}
}

// C-FRAMES.2: the docs resource documents the edit-location and neighbour lanes and the
// fusion, with the bounds the code enforces.
func TestTaskSearchDocDocumentsTheFusedLanes(t *testing.T) {
	order := make([]string, 0, len(workspaceops.TaskLaneOrder()))
	for _, lane := range workspaceops.TaskLaneOrder() {
		order = append(order, "`"+lane+"`")
	}
	for _, want := range []string{"`editloc`", "`lane=editloc:`", "`neighbour`", "`lane=neighbour: neighbour of",
		"reciprocal rank fusion (RRF, K=60)", "rank offset of 3", "innermost repository frame leads the page",
		fmt.Sprintf("top %d frame or identifier symbols whatever `limit` is", workspaceops.TaskMaxNeighbourSeeds),
		fmt.Sprintf("each seed read at most %d times", workspaceops.TaskNeighbourMaxReads),
		fmt.Sprintf("at most %d index-only reads per answer", workspaceops.TaskMaxNeighbourSeeds*workspaceops.TaskNeighbourMaxReads),
		"the lane order " + strings.Join(order, ", ") + ".",
		"then every range the identifier or path lane produced",
		"`its callee, declared at`", "`its caller, calling it at`", "`its caller, declared at`"} {
		if !strings.Contains(taskSearchDoc, want) {
			t.Errorf("taskSearchDoc must state %q", want)
		}
	}
}
