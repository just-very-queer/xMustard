package workspaceops

import (
	"testing"

	"xmustard/api-go/internal/govstore"
)

// A foreign shared entry (WS-30e) declares paths in ITS OWN repository, so the target's
// focus paths must not score it. Without the guard, a borrowed memory anchored on a path
// that happens to exist in the target — README.md, go.mod — would be boosted by unrelated
// target changes and could clear the relevance gate on a match that is not about it.
func TestForeignEntryPathsDoNotScoreAgainstTheTargetTree(t *testing.T) {
	focus := []string{"README.md", "api-go"}
	local := govstore.RankEntry{ID: "local", Workspace: "ws-1", Scope: ScopeWorkspace,
		Paths: []string{"README.md", "api-go/internal/x.go"}}
	foreignEntry := govstore.RankEntry{ID: "foreign", Workspace: "ws-2", Scope: ScopeGlobal,
		Paths: []string{"README.md", "api-go/internal/x.go"}}
	sig := newRecallSignals([]govstore.RankEntry{local, foreignEntry}, map[string]float64{}, focus, "ws-1")
	// the anchor boost map is the other target-tree-derived signal: a foreign row must
	// ignore it too, even if one was recorded for it
	sig.anchorBoost = map[string]float64{"foreign": 1.0}
	sig.anchorWhy = map[string][]string{"foreign": {"a target anchor"}}

	gotLocal, gotForeign := sig.score(local), sig.score(foreignEntry)
	if gotLocal.Path == 0 && gotLocal.Anchor == 0 {
		t.Fatalf("the control did not score a local entry on the focus paths: %+v", gotLocal)
	}
	if gotForeign.Path != 0 || gotForeign.Anchor != 0 {
		t.Fatalf("a foreign entry scored against the target's focus paths or anchors: path=%v anchor=%v", gotForeign.Path, gotForeign.Anchor)
	}

	// a workspace-less entry (the tests that build signals directly, and any older row)
	// is not foreign: it still scores, which is what the empty-target case is for
	plain := govstore.RankEntry{ID: "plain", Scope: ScopeWorkspace, Paths: []string{"README.md"}}
	if s := newRecallSignals([]govstore.RankEntry{plain}, map[string]float64{}, focus, ""); s.score(plain).Path == 0 {
		t.Fatal("with no target set, an entry must still score on focus paths")
	}
}

// drift_checked counts the candidates a recall actually hashed. A foreign shared entry is
// never hashed against the target's tree, so it must not be reported as a check that
// happened: the integer is the count of local candidates, not the window size.
func TestDriftCheckedCountsOnlyHashedCandidates(t *testing.T) {
	dir := singleAgentDir(t)
	mine := propose(t, dir, "ws-2", "author-a", "toolchain image", "the home image pins the toolchain omega",
		func(r *ProposeContextRequest) { r.Visibility = ScopeGlobal })
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)
	// ws-2's own read hashes its local entry; the ws-1 read that borrows it must count
	// only ws-1's own (here: none) candidate
	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if len(ids(res)) == 0 || !containsID(ids(res), mine.ID) {
		t.Fatalf("setup: the foreign entry was not served: %v", ids(res))
	}
	if dc, _ := res["drift_checked"].(int); dc != 0 {
		t.Fatalf("drift_checked = %d with only a foreign candidate served; want 0 (nothing was hashed)", dc)
	}
}

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
