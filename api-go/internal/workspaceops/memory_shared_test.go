package workspaceops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// seedSharedGrant writes a grant and, when state is non-empty, an applicability row.
// It is the operator side of the sharing flow as ShareMemory writes it; the read is what
// this item adds.
func seedSharedGrant(t *testing.T, dir, source, target, entryID, scope, state string) {
	t.Helper()
	admin := govstore.Actor{Principal: "admin"}
	storeUpdate(t, dir, source, func(tx govstore.Tx) error {
		if _, err := tx.Grant(context.Background(), govstore.GrantInput{SourceWorkspace: source,
			TargetWorkspace: target, Scope: scope, Permission: govstore.PermissionRead}, admin); err != nil {
			return err
		}
		if state == "" {
			return nil
		}
		_, err := tx.SetApplicability(context.Background(), entryID, target, state, admin)
		return err
	})
}

// A cross-workspace read (WS-30e) is opt-in, additive and narrow. It serves a foreign
// global memory of the CALLER only when a live grant names its scope and its
// applicability in the queried workspace is verified_here on the served revision; it
// labels the borrowed entry with its source workspace and standing; and it refuses a
// request that names no principal rather than falling back to the default store.
func TestCrossWorkspaceRecallServesOnlyGrantedVerifiedGlobals(t *testing.T) {
	dir := singleAgentDir(t)
	mine := propose(t, dir, "ws-2", "author-a", "toolchain image", "the home image pins the toolchain omega",
		func(r *ProposeContextRequest) { r.Visibility = ScopeGlobal })
	other := propose(t, dir, "ws-2", "author-b", "foreign private", "someone else's omega note",
		func(r *ProposeContextRequest) { r.Visibility = ScopePrivate })
	local := propose(t, dir, "ws-1", "author-a", "local image", "the workspace image pins omega locally")

	// without the mode, nothing crosses: ws-1 sees only its own memory
	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a"})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a plain recall served a foreign memory: %v", ids(res))
	}
	if !slices.Contains(ids(res), local.ID) {
		t.Fatalf("a plain recall dropped the workspace's own memory: %v", ids(res))
	}

	// with the mode but no grant, still nothing crosses
	res = recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("include_shared without a grant served a foreign memory: %v", ids(res))
	}

	// a grant to ANOTHER workspace does not widen this one: the target is the queried
	// workspace, never a caller-named one
	seedSharedGrant(t, dir, "ws-2", "ws-3", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)
	res = recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a grant to another workspace widened ws-1: %v", ids(res))
	}

	// the grant to ws-1 with a verified_here standing on the served revision admits it,
	// labelled with its source and standing; the other principal's private memory and
	// the workspace-scoped memory never cross
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)
	res = recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if !slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a granted, verified global memory was not served: %v", ids(res))
	}
	if slices.Contains(ids(res), other.ID) {
		t.Fatalf("another principal's private memory crossed: %v", ids(res))
	}
	var served *ContextEntry
	for _, e := range entriesOf(res) {
		if e.ID == mine.ID {
			served = &e
		}
	}
	if served == nil || served.SourceWorkspace != "ws-2" || served.Applicability != govstore.ApplicabilityVerifiedHere {
		t.Fatalf("the foreign entry is not labelled with its source and standing: %+v", served)
	}
	// the local memory carries no source/applicability label
	for _, e := range entriesOf(res) {
		if e.ID == local.ID && (e.SourceWorkspace != "" || e.Applicability != "") {
			t.Fatalf("a local memory was labelled as foreign: %+v", e)
		}
	}

	// foreign_unchecked and stale are not authority in the target, even with a grant
	for _, state := range []string{govstore.ApplicabilityForeignUnchecked, govstore.ApplicabilityStale} {
		seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, state)
		res = recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
		if slices.Contains(ids(res), mine.ID) {
			t.Fatalf("applicability %q still crossed: %v", state, ids(res))
		}
	}
}

// A grant of the WRONG scope is not authority: a workspace grant does not admit a global
// memory, and a global grant does not admit a private one.
func TestCrossWorkspaceGrantMustNameTheMemoryScope(t *testing.T) {
	dir := singleAgentDir(t)
	mine := propose(t, dir, "ws-2", "author-a", "toolchain image", "the home image pins omega",
		func(r *ProposeContextRequest) { r.Visibility = ScopeGlobal })
	// a workspace-scoped grant to ws-1 does not reach a global memory
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeWorkspace, govstore.ApplicabilityVerifiedHere)
	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "home image omega", Caller: "author-a", IncludeShared: true})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a workspace-scoped grant admitted a global memory: %v", ids(res))
	}
}

// include_shared needs a named principal: an anonymous or open-mode request has no
// user-level namespace of its own, so asking for one is a refusal, never a silent
// fallback to the default workspace store.
func TestCrossWorkspaceRecallRefusesWithoutANamedPrincipal(t *testing.T) {
	dir := singleAgentDir(t)
	for _, caller := range []string{"", OpenModeIdentity} {
		_, err := RecallWith(context.Background(), dir, "ws-1",
			RecallRequest{Query: "anything", Caller: caller, IncludeShared: true})
		if err == nil || !IsInvalidInput(err) {
			t.Fatalf("caller %q: include_shared must be refused, got %v", caller, err)
		}
	}
	// a plain recall from the same callers still answers
	if _, err := RecallWith(context.Background(), dir, "ws-1", RecallRequest{Query: "anything"}); err != nil {
		t.Fatalf("a plain recall must still answer: %v", err)
	}
}

// A cross-workspace read binds only the queried workspace's store and the stores a
// grant names: there is no request field that points the query at another store, so a
// shared read cannot be steered by a caller.
func TestASharedReadCannotNameItsSourceStore(t *testing.T) {
	dir := singleAgentDir(t)
	mine := propose(t, dir, "ws-2", "author-a", "toolchain image", "the home image pins omega",
		func(r *ProposeContextRequest) { r.Visibility = ScopeGlobal })
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)
	// ws-1's own read sees the ws-2 memory only through the ws-2→ws-1 grant...
	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "home image omega", Caller: "author-a", IncludeShared: true})
	if !slices.Contains(ids(res), mine.ID) {
		t.Fatalf("the granted memory was not served: %v", ids(res))
	}
	// ...and ws-3, which no grant targets, sees none of it even with the same caller
	res = recallWith(t, dir, "ws-3", RecallRequest{Query: "home image omega", Caller: "author-a", IncludeShared: true})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a workspace with no grant saw the shared memory: %v", ids(res))
	}
}

// A foreign shared entry's path anchors name files in ITS OWN repository. Serving it
// from another workspace must not hash them against THAT workspace's root — every one
// would read as missing and flag the memory stale — so the cross-workspace read keeps
// the drift its own store recorded and nothing more.
func TestAForeignSharedEntryIsNotFlaggedStaleByTheTargetsTree(t *testing.T) {
	dir := singleAgentDir(t)
	// ws-2 has a real repo with the anchored file; ws-1's root is a DIFFERENT repo that
	// does not contain it
	otherRepo, targetRepo := t.TempDir(), t.TempDir()
	for ws, root := range map[string]string{"ws-2": otherRepo, "ws-1": targetRepo} {
		if err := writeJSON(filepath.Join(dir, "workspaces", ws, "snapshot.json"),
			map[string]any{"workspace": map[string]any{"workspace_id": ws, "root_path": root}}); err != nil {
			t.Fatalf("snapshot %s: %v", ws, err)
		}
	}
	if err := os.WriteFile(filepath.Join(otherRepo, "tool.go"), []byte("package tool\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mine := propose(t, dir, "ws-2", "author-a", "toolchain image", "the home image pins the toolchain omega",
		func(r *ProposeContextRequest) { r.Visibility = ScopeGlobal; r.Paths = []string{"tool.go"} })
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)

	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	var served *ContextEntry
	for _, e := range entriesOf(res) {
		if e.ID == mine.ID {
			served = &e
		}
	}
	if served == nil {
		t.Fatalf("the granted memory was not served: %v", ids(res))
	}
	// the fixture is real only if the entry carries a baseline that would look missing in
	// the target tree; otherwise the check would pass for the wrong reason
	if len(served.PathHashes) == 0 {
		t.Fatalf("the fixture entry carries no path baseline: %+v", served)
	}
	if served.Stale || len(served.StalePaths) != 0 {
		t.Fatalf("a foreign memory was flagged stale by the target workspace's tree: stale=%t paths=%v", served.Stale, served.StalePaths)
	}
	// the control: hashed against the target root, the same anchors WOULD read as stale,
	// so the guard (not an empty baseline) is what keeps the served entry clean
	control := *served
	computeStaleness(targetRepo, &control)
	if !control.Stale {
		t.Fatalf("the control did not flag stale, so the test proves nothing: %+v", control)
	}
}

// The Go half of the grant check must agree with govstore's SQL branch row for row: a
// ws-2 grant that names a collection owned by a THIRD workspace, or that is addressed to
// a third workspace, must not admit the collection's member into ws-1 — even though the
// entry is a member and its applicability in ws-1 is verified_here. Collection grants are
// not written by any production path yet (only tests and a future WS-29c/d writer), so a
// divergence here would lie dormant until that writer lands.
func TestACollectionGrantFromAThirdWorkspaceDoesNotCross(t *testing.T) {
	dir := singleAgentDir(t)
	mine := propose(t, dir, "ws-2", "author-a", "toolchain image", "the home image pins the toolchain omega",
		func(r *ProposeContextRequest) { r.Visibility = ScopeGlobal })
	admin := govstore.Actor{Principal: "admin"}
	var ws3col, ws1col govstore.Collection
	storeUpdate(t, dir, "ws-2", func(tx govstore.Tx) error {
		var err error
		if ws3col, err = tx.CreateCollection(context.Background(), govstore.CollectionInput{Name: "ws3", OwnerWorkspace: "ws-3"}, admin); err != nil {
			return err
		}
		if ws1col, err = tx.CreateCollection(context.Background(), govstore.CollectionInput{Name: "ws1", OwnerWorkspace: "ws-1"}, admin); err != nil {
			return err
		}
		// a ws-2 grant naming ws-3's collection, then the entry added to it (the grant
		// reaches ws-3, so AddToCollection accepts the membership)
		if _, err = tx.Grant(context.Background(), govstore.GrantInput{SourceWorkspace: "ws-2",
			CollectionID: ws3col.ID, Scope: ScopeGlobal, Permission: govstore.PermissionRead}, admin); err != nil {
			return err
		}
		if _, err = tx.AddToCollection(context.Background(), ws3col.ID, mine.ID, admin); err != nil {
			return err
		}
		_, err = tx.SetApplicability(context.Background(), mine.ID, "ws-1", govstore.ApplicabilityVerifiedHere, admin)
		return err
	})
	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a grant naming a ws-3 collection admitted the entry into ws-1: %v", ids(res))
	}

	// the same grant addressed to ws-1 as well: still not authority — the collection's
	// owner is ws-3
	storeUpdate(t, dir, "ws-2", func(tx govstore.Tx) error {
		_, err := tx.Grant(context.Background(), govstore.GrantInput{SourceWorkspace: "ws-2",
			TargetWorkspace: "ws-1", CollectionID: ws3col.ID, Scope: ScopeGlobal, Permission: govstore.PermissionRead}, admin)
		return err
	})
	res = recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a grant addressed to ws-1 but naming a ws-3 collection admitted it: %v", ids(res))
	}

	// the control: a grant naming ws-1's OWN collection, addressed to nobody, admits the
	// member — proving the refusals above are about owner and address, not collections
	storeUpdate(t, dir, "ws-2", func(tx govstore.Tx) error {
		if _, err := tx.Grant(context.Background(), govstore.GrantInput{SourceWorkspace: "ws-2",
			CollectionID: ws1col.ID, Scope: ScopeGlobal, Permission: govstore.PermissionRead}, admin); err != nil {
			return err
		}
		_, err := tx.AddToCollection(context.Background(), ws1col.ID, mine.ID, admin)
		return err
	})
	res = recallWith(t, dir, "ws-1", RecallRequest{Query: "home image toolchain omega", Caller: "author-a", IncludeShared: true})
	if !slices.Contains(ids(res), mine.ID) {
		t.Fatalf("a grant naming the target's own collection did not admit the member: %v", ids(res))
	}
}

// A foreign shared entry is subject to the same rank-state filter as a local one. The
// SQL branch and this Go re-check are two restatements of one rule, so both must keep a
// row the read's states do not name out of the view. Here the SQL is bypassed by
// feeding sharedVisible a foreign entry directly, so the test proves the GO half alone
// refuses a retracted/pending row — the defence the round-3 unparenthesised OR defeated.
func TestSharedVisibleEnforcesTheRankStateItself(t *testing.T) {
	dir := singleAgentDir(t)
	mine := promoteForeignGlobal(t, dir, "ws-2", "author-a", "toolchain image",
		"the home image pins the toolchain omega", "tool.go")
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)

	err := memoryView(context.Background(), dir, "ws-1", func(r govstore.Reader) error {
		ranked, err := r.Ranking(context.Background(), govstore.RankQuery{WorkspaceID: "ws-1", Caller: "author-a",
			IncludeShared: true})
		if err != nil {
			return err
		}
		var foreign govstore.RankEntry
		for _, e := range ranked {
			if e.ID == mine.ID {
				foreign = e
			}
		}
		if foreign.ID == "" {
			t.Fatalf("the fixture did not rank the foreign entry: %+v", ranked)
		}
		// the served view (what the request asked for) admits it
		kept, err := sharedVisible(context.Background(), r, sharedRead{target: "ws-1", caller: "author-a",
			states: []string{govstore.RankServed}}, []govstore.RankEntry{foreign})
		if err != nil || len(kept) != 1 {
			t.Fatalf("the served view refused a served foreign row: kept=%d err=%v", len(kept), err)
		}
		// the pending view does not: the row is served, not pending, so the Go half must
		// drop it even though the SQL admitted it
		kept, err = sharedVisible(context.Background(), r, sharedRead{target: "ws-1", caller: "author-a",
			states: []string{govstore.RankPending}}, []govstore.RankEntry{foreign})
		if err != nil {
			t.Fatal(err)
		}
		if len(kept) != 0 {
			t.Fatalf("the Go half kept a served foreign row in a pending read: %+v", kept)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// promoteForeignGlobal proposes a global memory in ws as author and promotes it with a
// single-agent data dir (which promotes on the author's word), returning the entry.
func promoteForeignGlobal(t *testing.T, dir, ws, author, title, content, path string) *ContextEntry {
	t.Helper()
	return propose(t, dir, ws, author, title, content, func(r *ProposeContextRequest) {
		r.Visibility = ScopeGlobal
		r.Paths = []string{path}
	})
}

// A borrow label survives every render: compact and names-only carry source_workspace
// and applicability, so a caller cannot mistake a borrowed memory for a local one
// (round 3: only the full render labelled it).
func TestEveryRecallRenderLabelsAForeignEntry(t *testing.T) {
	dir := singleAgentDir(t)
	local := propose(t, dir, "ws-1", "author-a", "local image", "the workspace image pins omega locally")
	mine := promoteForeignGlobal(t, dir, "ws-2", "author-a", "toolchain image",
		"the home image pins the toolchain omega", "tool.go")
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)

	check := func(name string, entries []any) {
		t.Helper()
		var mineSeen, localSeen bool
		for _, raw := range entries {
			switch e := raw.(type) {
			case ContextEntry:
				switch e.ID {
				case mine.ID:
					mineSeen = e.SourceWorkspace == "ws-2" && e.Applicability == govstore.ApplicabilityVerifiedHere
				case local.ID:
					localSeen = e.SourceWorkspace == "" && e.Applicability == ""
				}
			case RecallLine:
				switch e.ID {
				case mine.ID:
					mineSeen = e.SourceWorkspace == "ws-2" && e.Applicability == govstore.ApplicabilityVerifiedHere
				case local.ID:
					localSeen = e.SourceWorkspace == "" && e.Applicability == ""
				}
			case RecallName:
				switch e.ID {
				case mine.ID:
					mineSeen = e.SourceWorkspace == "ws-2" && e.Applicability == govstore.ApplicabilityVerifiedHere
				case local.ID:
					localSeen = e.SourceWorkspace == "" && e.Applicability == ""
				}
			}
		}
		if !mineSeen {
			t.Fatalf("%s: the foreign entry is not labelled with its source and standing: %+v", name, entries)
		}
		if !localSeen {
			t.Fatalf("%s: the local entry is wrongly labelled as foreign: %+v", name, entries)
		}
	}
	for name, req := range map[string]RecallRequest{
		"full":    {Query: "image toolchain omega", Caller: "author-a", IncludeShared: true},
		"compact": {Query: "image toolchain omega", Caller: "author-a", IncludeShared: true, Render: "compact"},
		"names":   {Query: "image toolchain omega", Caller: "author-a", IncludeShared: true, NamesOnly: true},
	} {
		res := recallWith(t, dir, "ws-1", req)
		var entries []any
		switch es := res["entries"].(type) {
		case []ContextEntry:
			for _, e := range es {
				entries = append(entries, e)
			}
		case []RecallLine:
			for _, e := range es {
				entries = append(entries, e)
			}
		case []RecallName:
			for _, e := range es {
				entries = append(entries, e)
			}
		default:
			t.Fatalf("%s: unexpected entries type %T", name, res["entries"])
		}
		check(name, entries)
	}
}

// Two memories in DIFFERENT stores declare paths in different repositories, so a
// foreign shared entry is never paired with a local one for a claim, contradiction or
// path-overlap conflict (round 3: pairing reported overlaps across repositories).
func TestAForeignEntryNeverPairsWithALocalEntryForConflicts(t *testing.T) {
	dir := singleAgentDir(t)
	// both name README.md and state conflicting ports: without the store check this is
	// a T2 contradiction plus a T3 path overlap
	local := propose(t, dir, "ws-1", "author-a", "service port",
		"The service listens on port 8081 in README.md.", func(r *ProposeContextRequest) {
			r.Paths = []string{"README.md"}
		})
	mine := propose(t, dir, "ws-2", "author-a", "service port",
		"The service should listen on port 9090 in README.md.", func(r *ProposeContextRequest) {
			r.Visibility = ScopeGlobal
			r.Paths = []string{"README.md"}
		})
	seedSharedGrant(t, dir, "ws-2", "ws-1", mine.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)

	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "service port", Caller: "author-a", IncludeShared: true, Limit: 10})
	// prove the fixture is real: both entries are on the page
	if !slices.Contains(ids(res), mine.ID) || !slices.Contains(ids(res), local.ID) {
		t.Fatalf("the fixture did not serve both entries: %v", ids(res))
	}
	for _, c := range res["conflicts"].([]MemoryConflict) {
		if slices.Contains(c.EntryIDs, mine.ID) && slices.Contains(c.EntryIDs, local.ID) {
			t.Fatalf("a foreign and a local entry were paired for a conflict: %+v", c)
		}
	}
}

// A foreign shared entry's references are not resolved in the target (finding 1 of the
// merge review): its source store's retired entries, their replacements and their
// duplicates are not the target's memory, and a grant reaches only the memory it names.
// The shared global memory G names an entry R1 of its source workspace, R1 is then
// superseded by R2, a workspace-scoped memory of the source that was never shared. A
// recall in the target serves G, but neither R2's id nor its title, in any render, and G
// carries no refs_stale at all (not even R1's lifecycle, which is source-store state).
func TestASharedEntrysStaleReferenceDoesNotLeakItsSourceStore(t *testing.T) {
	dir := singleAgentDir(t)
	old := propose(t, dir, "ws-2", "author-a", "zephyr cache rule", "the zephyr cache is keyed by path")
	shared := promoteForeignGlobal(t, dir, "ws-2", "author-a", "zephyr toolchain",
		"the zephyr toolchain follows "+old.ID+" for its cache", "tool.go")
	replacement, err := Remember(dir, "ws-2", RememberRequest{Op: "supersede", ProposeContextRequest: ProposeContextRequest{
		Title: "quokka replacement secret", Content: "the zephyr cache is keyed by path and branch", Permission: "readwrite",
		Supersedes: []string{old.ID}}}, ContextActor{ID: "author-a"})
	if err != nil {
		t.Fatal(err)
	}
	seedSharedGrant(t, dir, "ws-2", "ws-1", shared.ID, ScopeGlobal, govstore.ApplicabilityVerifiedHere)

	// the fixture is real: in its own workspace, G's reference dangles and offers R2
	home := recallWith(t, dir, "ws-2", RecallRequest{Query: "zephyr toolchain", Caller: "author-a", Limit: 10})
	var offered bool
	for _, e := range entriesOf(home) {
		if e.ID == shared.ID && len(e.RefsStale) == 1 && len(e.RefsStale[0].Candidates) > 0 &&
			e.RefsStale[0].Candidates[0].ID == replacement.ID {
			offered = true
		}
	}
	if !offered {
		t.Fatalf("fixture: in ws-2 the shared memory's reference does not offer %s: %+v", replacement.ID, entriesOf(home))
	}

	for name, req := range map[string]RecallRequest{
		"full":    {Query: "zephyr toolchain", Caller: "author-a", IncludeShared: true, Limit: 10},
		"compact": {Query: "zephyr toolchain", Caller: "author-a", IncludeShared: true, Limit: 10, Render: "compact"},
		"names":   {Query: "zephyr toolchain", Caller: "author-a", IncludeShared: true, Limit: 10, NamesOnly: true},
	} {
		res := recallWith(t, dir, "ws-1", req)
		if !slices.Contains(ids(res), shared.ID) {
			t.Fatalf("%s: the shared memory was not served in ws-1: %v", name, ids(res))
		}
		if _, ok := res["refs_stale_unavailable"]; ok {
			t.Fatalf("%s: the refs pass failed: %v", name, res["refs_stale_unavailable"])
		}
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), replacement.ID) || strings.Contains(string(b), replacement.Title) {
			t.Fatalf("%s: a non-shared ws-2 memory leaked into ws-1: %s", name, b)
		}
		if strings.Contains(string(b), "refs_stale\"") {
			t.Fatalf("%s: a foreign entry carries refs_stale resolved against its source store: %s", name, b)
		}
	}
}

// A local entry's references resolve only in the queried workspace: a ws-1 memory that
// names a retired ws-2 entry's id is not told that entry's lifecycle, and is never offered
// ws-2's replacement as a candidate. An id of another workspace is treated like any id
// the queried store does not hold.
func TestALocalEntrysReferenceCandidatesStayInTheQueriedWorkspace(t *testing.T) {
	dir := singleAgentDir(t)
	old := propose(t, dir, "ws-2", "author-a", "zephyr cache rule", "the zephyr cache is keyed by path")
	local := propose(t, dir, "ws-1", "author-a", "zephyr cite", "the zephyr toolchain follows "+old.ID+" for its cache")
	replacement, err := Remember(dir, "ws-2", RememberRequest{Op: "supersede", ProposeContextRequest: ProposeContextRequest{
		Title: "quokka replacement secret", Content: "the zephyr cache is keyed by path and branch", Permission: "readwrite",
		Supersedes: []string{old.ID}}}, ContextActor{ID: "author-a"})
	if err != nil {
		t.Fatal(err)
	}
	res := recallWith(t, dir, "ws-1", RecallRequest{Query: "zephyr toolchain", Caller: "author-a", Limit: 10})
	if !slices.Contains(ids(res), local.ID) {
		t.Fatalf("the local memory was not served: %v", ids(res))
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), replacement.ID) || strings.Contains(string(b), replacement.Title) {
		t.Fatalf("another workspace's memory was offered as a candidate: %s", b)
	}
	for _, e := range entriesOf(res) {
		if e.ID == local.ID && len(e.RefsStale) != 0 {
			t.Fatalf("a reference to another workspace's entry was resolved against it: %+v", e.RefsStale)
		}
	}
}
