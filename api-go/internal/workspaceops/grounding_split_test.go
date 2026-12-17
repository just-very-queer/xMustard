package workspaceops

import (
	"encoding/json"
	"strings"
	"testing"
)

// The section split of grounding.go must not change the `ground` wire shape: the
// same keys, in the same order, with the same values. ("unknown" is added only
// when a field could not be determined; see grounding_unknown_test.go. WS-22 added
// "baseline" after "drift"; WS-31 added "memory_revision" and "memory_budget" after
// "memory_pressure", with "onboarding" and "memory_delta" only when they apply.
// C-SEVERED.1 added "broken_callers" after "broken_contracts", with
// "broken_caller_rows" only when there are any; C-COMPANIONS added "likely_missed"
// after them, when there are changed files.)
func TestGroundingSplitKeepsWireShape(t *testing.T) {
	dataDir, ws := seedGroundBenchWorkspace(t)
	g, err := BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"workspace_id", "drift", "baseline", "changed_files", "dirty_symbols", "contract_breaks", "broken_contracts",
		// C-SEVERED.1: the callers outside the change still naming a broken export
		"broken_callers",
		// C-COMPANIONS: the working changes' co-change companions, from the cache only
		"likely_missed", "coverage", "index_status", "recent_failed_runs", "blocked_by_dirty_state", "blocked_by_failing_verification", "stale_memory",
		"stale_memory_checked", "stale_memory_total", "stale_memory_complete", "memory_verification_modes",
		"pending_for_you", "memory_pressure", "memory_revision", "memory_budget",
		// the consolidation queue (WS-32a): a count when the queue is empty, and the jobs
		// themselves when there are any, which the fixture below does not hold
		"consolidation_jobs_total", "at_risk_memories", "summary", "generated_at"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("ground keys changed:\n got %v\nwant %v", keys, want)
	}
	if *g.ChangedFiles != 1 || *g.DirtySymbols != 1 || *g.ContractBreaks != 1 || len(g.BrokenContracts) != 1 || g.BrokenCallers == nil || *g.BrokenCallers != 0 ||
		len(g.RecentFailedRuns) != 4 || !*g.BlockedByDirtyState || !*g.BlockedByFailingVerification ||
		*g.StaleMemory != 0 || *g.StaleMemoryTotal != 50 || g.StaleMemoryChecked != 50 || !g.StaleMemoryComplete || len(g.Unknown) != 0 {
		t.Fatalf("ground values changed: %s", raw)
	}
	if b := g.Baseline; b == nil || *b.Head != "abc" || b.IndexedAt != "2026-09-25T00:00:00Z" || !b.Auto || b.Reason != "registration" || b.Held != "" {
		t.Fatalf("baseline = %+v", b)
	}
	if want := "1 changed file(s), 1 dirty symbol(s), 1 contract break(s), 4 failed run(s), 0 stale memory."; g.Summary != want {
		t.Fatalf("summary = %q, want %q", g.Summary, want)
	}
	if string(g.Coverage) == "" || !strings.Contains(string(g.Coverage), `"go":{"supported":1`) {
		t.Fatalf("coverage = %s", g.Coverage)
	}
}
