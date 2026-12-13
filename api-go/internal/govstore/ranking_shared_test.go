package govstore

import (
	"context"
	"maps"
	"slices"
	"testing"
)

// A cross-workspace read is opt-in (WS-30e) and reaches a foreign row only through an
// explicit grant plus a verified_here applicability on the served revision. It never
// reaches a foreign row otherwise: not without the mode, not without the grant, not
// with a revoked one, not with foreign_unchecked or stale standing, and not with a
// recheck of an older revision. It also only ever reaches the caller's OWN global
// memory, whatever the grant says.
func TestCrossWorkspaceReadRequiresGrantAndVerifiedApplicability(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, newClock())
	admin := Actor{Principal: "admin"}

	// one global memory per workspace, each keyed by its author. The two approving
	// principals are never the author, so a peer promotion always has its quorum.
	insert := func(id, ws, scope, key string, author Actor) {
		mustUpdate(t, s, func(tx Tx) error {
			_, err := tx.InsertEntry(ctx, NewEntry{ID: id, WorkspaceID: ws, Title: id, Content: id + " body",
				Scope: scope, ScopeKey: key}, author)
			return err
		})
		for _, v := range []Actor{alice, bob, carol} {
			if v.Principal != author.Principal {
				vote(t, s, id, v, VerdictApprove)
			}
		}
		promotePeer(t, s, id)
	}
	insert("home", "ws1", "global", "alice", alice)
	insert("mine", "ws2", "global", "alice", alice)
	insert("theirs", "ws2", "global", "bob", bob)
	insert("shared_scope", "ws2", "workspace", "", alice)

	// ws2 admits alice's global memory: a live grant of scope global to ws1
	mustUpdate(t, s, func(tx Tx) error {
		if _, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", TargetWorkspace: "ws1",
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		_, err := tx.SetApplicability(ctx, "mine", "ws1", ApplicabilityVerifiedHere, admin)
		return err
	})

	// without the mode, the read is the workspace's own view and nothing crosses
	plain := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice"})
	if plain["mine"] {
		t.Fatalf("a plain ranking served a foreign row: %v", slices.Sorted(maps.Keys(plain)))
	}
	// with the mode, only the granted, verified foreign global memory of THIS caller is
	// served: not bob's global memory, and not alice's workspace-scoped one in ws2
	got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true})
	if !got["home"] || !got["mine"] {
		t.Fatalf("cross-workspace read served %v, want home and mine", slices.Sorted(maps.Keys(got)))
	}
	if got["theirs"] || got["shared_scope"] {
		t.Fatalf("cross-workspace read served %v, want neither another principal's memory nor a non-global one", slices.Sorted(maps.Keys(got)))
	}

	// foreign_unchecked and stale are not authority anywhere: the grant stands, the
	// standing does not, so the row drops out
	for _, state := range []string{ApplicabilityForeignUnchecked, ApplicabilityStale} {
		mustUpdate(t, s, func(tx Tx) error {
			_, err := tx.SetApplicability(ctx, "mine", "ws1", state, admin)
			return err
		})
		if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["mine"] {
			t.Fatalf("applicability %q still served the foreign row", state)
		}
	}

	// a recheck of an older revision does not authorize the current text: the entry is
	// edited to revision 2 while the applicability row stays on revision 1
	mustUpdate(t, s, func(tx Tx) error {
		_, err := tx.SetApplicability(ctx, "mine", "ws1", ApplicabilityVerifiedHere, admin)
		return err
	})
	if !rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true})["mine"] {
		t.Fatal("a verified_here row on the served revision must admit the foreign entry")
	}
	mustUpdate(t, s, func(tx Tx) error {
		// Activate serves revision 2 at once, which clears promotion (the served text
		// changed); the new revision needs its own peer quorum, so it is approved and
		// re-promoted
		if _, err := tx.AppendRevision(ctx, RevisionInput{EntryID: "mine", BaseRevision: 1, Op: "edit",
			Content: "mine body v2", Activate: true}, alice); err != nil {
			return err
		}
		for _, v := range []Actor{bob, carol} {
			if _, err := tx.RecordVote(ctx, VoteInput{EntryID: "mine", Verdict: VerdictApprove}, v); err != nil {
				return err
			}
		}
		_, err := tx.SetPromotion(ctx, "mine", Promotion{Status: StatusVerified, Promoted: true,
			VerificationMode: ModePeerVerified}, alice)
		return err
	})
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["mine"] {
		t.Fatalf("a recheck of revision 1 authorized revision 2's text: %v", slices.Sorted(maps.Keys(got)))
	}
	// rechecking the served revision restores it
	mustUpdate(t, s, func(tx Tx) error {
		_, err := tx.SetApplicability(ctx, "mine", "ws1", ApplicabilityVerifiedHere, admin)
		return err
	})
	if !rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true})["mine"] {
		t.Fatal("a fresh recheck of the served revision must admit the foreign entry again")
	}

	// revoking the grant closes the read even though the standing is still verified
	grants, err := s.ListGrants(ctx, GrantFilter{SourceWorkspace: "ws2", TargetWorkspace: "ws1"})
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants = %+v, %v", grants, err)
	}
	mustUpdate(t, s, func(tx Tx) error {
		_, err := tx.Revoke(ctx, grants[0].ID, admin)
		return err
	})
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["mine"] {
		t.Fatalf("a revoked grant still served the foreign row: %v", slices.Sorted(maps.Keys(got)))
	}
}

// A collection grant reaches the entries the collection actually holds, and only them.
func TestCrossWorkspaceCollectionGrantReachesItsMembersOnly(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, newClock())
	admin := Actor{Principal: "admin"}
	insert := func(id, key string, author Actor) {
		mustUpdate(t, s, func(tx Tx) error {
			_, err := tx.InsertEntry(ctx, NewEntry{ID: id, WorkspaceID: "ws2", Title: id, Content: id + " body",
				Scope: "global", ScopeKey: key}, author)
			return err
		})
		for _, v := range []Actor{alice, bob, carol} {
			if v.Principal != author.Principal {
				vote(t, s, id, v, VerdictApprove)
			}
		}
		promotePeer(t, s, id)
	}
	insert("member", "alice", alice)
	insert("outsider", "alice", alice)
	var col Collection
	mustUpdate(t, s, func(tx Tx) error {
		var err error
		if col, err = tx.CreateCollection(ctx, CollectionInput{Name: "team", OwnerWorkspace: "ws1"}, admin); err != nil {
			return err
		}
		if _, err = tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", CollectionID: col.ID,
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		if _, err = tx.AddToCollection(ctx, col.ID, "member", admin); err != nil {
			return err
		}
		for _, id := range []string{"member", "outsider"} {
			if _, err = tx.SetApplicability(ctx, id, "ws1", ApplicabilityVerifiedHere, admin); err != nil {
				return err
			}
		}
		return nil
	})
	got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true})
	if !got["member"] || got["outsider"] {
		t.Fatalf("collection-grant read served %v, want the member only", slices.Sorted(maps.Keys(got)))
	}
}

// A collection grant is addressed the way the store's own collection rule addresses
// one: the collection must be owned by the QUERIED workspace and the grant must name
// that workspace or nobody. A grant whose collection belongs to a THIRD workspace, or
// which is addressed to a third workspace, admits nothing into the read's workspace even
// when the entry is a member and its applicability here is verified_here. This is the
// hole the direct arm and a collection arm of the wrong breadth would open together: a
// ws-2 grant naming a ws-3 collection must not make a ws-2 memory readable in ws-1.
func TestCrossWorkspaceCollectionGrantRespectsOwnerAndAddress(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, newClock())
	admin := Actor{Principal: "admin"}
	mustUpdate(t, s, func(tx Tx) error {
		_, err := tx.InsertEntry(ctx, NewEntry{ID: "m", WorkspaceID: "ws2", Title: "m", Content: "m body",
			Scope: "global", ScopeKey: "alice"}, alice)
		return err
	})
	for _, v := range []Actor{alice, bob, carol} {
		if v.Principal != alice.Principal {
			vote(t, s, "m", v, VerdictApprove)
		}
	}
	promotePeer(t, s, "m")

	ws3col, ws1col := Collection{}, Collection{}
	mustUpdate(t, s, func(tx Tx) error {
		var err error
		// a collection owned by ws-3 (the third workspace) and one owned by ws-1 (the
		// read's target) so a working arm can be compared against the refusing ones
		if ws3col, err = tx.CreateCollection(ctx, CollectionInput{Name: "ws3", OwnerWorkspace: "ws3"}, admin); err != nil {
			return err
		}
		if ws1col, err = tx.CreateCollection(ctx, CollectionInput{Name: "ws1", OwnerWorkspace: "ws1"}, admin); err != nil {
			return err
		}
		// a ws-2 grant naming the ws-3 collection: the entry becomes a member because
		// the grant reaches ws-3, but ws-1 must not admit it
		if _, err = tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", CollectionID: ws3col.ID,
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		if _, err = tx.AddToCollection(ctx, ws3col.ID, "m", admin); err != nil {
			return err
		}
		_, err = tx.SetApplicability(ctx, "m", "ws1", ApplicabilityVerifiedHere, admin)
		return err
	})
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["m"] {
		t.Fatalf("a grant naming a ws-3 collection admitted the entry into ws-1: %v", slices.Sorted(maps.Keys(got)))
	}

	// a grant naming ws-3's collection AND addressed to ws-1 is still not authority in
	// ws-1: the collection's owner decides, and it is ws-3
	mustUpdate(t, s, func(tx Tx) error {
		_, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", TargetWorkspace: "ws1",
			CollectionID: ws3col.ID, Scope: "global", Permission: PermissionRead}, admin)
		return err
	})
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["m"] {
		t.Fatalf("a grant addressed to ws-1 but naming a ws-3 collection admitted it: %v", slices.Sorted(maps.Keys(got)))
	}

	// the own-workspace collection, addressed to nobody, does admit it: the control that
	// proves the refusals above are about OWNER and ADDRESS, not about collections
	mustUpdate(t, s, func(tx Tx) error {
		if _, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", CollectionID: ws1col.ID,
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		_, err := tx.AddToCollection(ctx, ws1col.ID, "m", admin)
		return err
	})
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); !got["m"] {
		t.Fatalf("a grant naming the target's own collection did not admit the member: %v", slices.Sorted(maps.Keys(got)))
	}
}

// A foreign row is subject to the SAME rank-state filter as a local one. The shared
// disjunct is one operand of admission, never a sibling of the state filter: without
// the parentheses around the whole OR, SQL's AND-before-OR precedence would serve a
// retracted, rejected, archived, expired or still-pending foreign row under the
// default status=promoted. Each state is created in ws2 with a live grant and a
// verified_here applicability on its served revision, then read from ws1.
func TestCrossWorkspaceReadRespectsTheRankStateFilter(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openTestStore(t, clk)
	admin := Actor{Principal: "admin"}

	// seed creates one global ws2 memory keyed by alice, promotes it with a peer quorum,
	// and grants ws1 a read of ws2's global scope plus a verified_here standing. The
	// caller returns the entry so a case can change its state afterwards.
	seed := func(id string) Entry {
		var e Entry
		mustUpdate(t, s, func(tx Tx) error {
			var err error
			if e, err = tx.InsertEntry(ctx, NewEntry{ID: id, WorkspaceID: "ws2", Title: id, Content: id + " body",
				Scope: "global", ScopeKey: "alice"}, alice); err != nil {
				return err
			}
			return nil
		})
		for _, v := range []Actor{bob, carol} {
			vote(t, s, id, v, VerdictApprove)
		}
		mustUpdate(t, s, func(tx Tx) error {
			if _, err := tx.SetPromotion(ctx, id, Promotion{Status: StatusVerified, Promoted: true,
				VerificationMode: ModePeerVerified}, alice); err != nil {
				return err
			}
			if _, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", TargetWorkspace: "ws1",
				Scope: "global", Permission: PermissionRead}, admin); err != nil {
				return err
			}
			_, err := tx.SetApplicability(ctx, id, "ws1", ApplicabilityVerifiedHere, admin)
			return err
		})
		return e
	}

	live := seed("live")
	if !rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true})[live.ID] {
		t.Fatal("the control: a served foreign row with a grant and verified_here must be read")
	}

	// retracted: the entry stays in ws2's store, the grant and standing stand, so only
	// the rank-state filter can keep it out. Before the fix this was served.
	mustUpdate(t, s, func(tx Tx) error {
		_, err := tx.Transition(ctx, "live", TransitionInput{To: LifecycleRetracted, Reason: "wrong"}, alice)
		return err
	})
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["live"] {
		t.Fatalf("a retracted foreign row was served under the default state: %v", slices.Sorted(maps.Keys(got)))
	}
	// a retracted row is in NO rank state, so no view reads it
	for _, state := range []string{RankServed, RankPending, RankExpired, RankSuperseded, RankMerged} {
		if rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true,
			States: []string{state}})[live.ID] {
			t.Fatalf("a retracted foreign row appeared in the %s view", state)
		}
	}
}

// A foreign row that is still pending at home is served only by a read that asks for
// pending, exactly like a local one. It reaches the ranking through the shared arm, so
// the bug served it under the default served/promoted view with no verifier gate.
func TestCrossWorkspacePendingForeignRowNeedsThePendingState(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, newClock())
	admin := Actor{Principal: "admin"}
	// a global ws2 proposal that is never promoted: pending, and its applicability here
	// is verified_here bound to its (only) revision
	mustUpdate(t, s, func(tx Tx) error {
		if _, err := tx.InsertEntry(ctx, NewEntry{ID: "pending", WorkspaceID: "ws2", Title: "pending",
			Content: "pending body", Scope: "global", ScopeKey: "alice"}, alice); err != nil {
			return err
		}
		if _, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", TargetWorkspace: "ws1",
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		_, err := tx.SetApplicability(ctx, "pending", "ws1", ApplicabilityVerifiedHere, admin)
		return err
	})
	// the default served view does not carry it
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true}); got["pending"] {
		t.Fatalf("a pending foreign row was served under the default served view: %v", slices.Sorted(maps.Keys(got)))
	}
	// the pending view does
	if got := rankingIDs(t, s, RankQuery{WorkspaceID: "ws1", Caller: "alice", IncludeShared: true,
		States: []string{RankPending}}); !got["pending"] {
		t.Fatalf("the pending view did not serve the pending foreign row: %v", slices.Sorted(maps.Keys(got)))
	}
}

// The batched reads the cross-workspace re-check uses agree with the per-row reads they
// replace: SharedGrants returns the live grants addressed to the target (or to nobody),
// SharedCollectionsOf returns only collections the TARGET OWNS that hold each entry, and
// SharedApplicability returns each entry's verified_here revision in the target. A
// revoked grant, a foreign-owned collection and a foreign_unchecked row are excluded.
func TestSharedBatchedReadsAgreeWithThePerRowReads(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, newClock())
	admin := Actor{Principal: "admin"}
	var ws1col, ws3col Collection
	mustUpdate(t, s, func(tx Tx) error {
		for _, id := range []string{"m", "n"} {
			if _, err := tx.InsertEntry(ctx, NewEntry{ID: id, WorkspaceID: "ws2", Title: id, Content: id + " body",
				Scope: "global", ScopeKey: "alice"}, alice); err != nil {
				return err
			}
		}
		var err error
		if ws1col, err = tx.CreateCollection(ctx, CollectionInput{Name: "ws1", OwnerWorkspace: "ws1"}, admin); err != nil {
			return err
		}
		if ws3col, err = tx.CreateCollection(ctx, CollectionInput{Name: "ws3", OwnerWorkspace: "ws3"}, admin); err != nil {
			return err
		}
		if _, err = tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", TargetWorkspace: "ws1",
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		if _, err = tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", CollectionID: ws1col.ID,
			Scope: "global", Permission: PermissionReadWrite}, admin); err != nil {
			return err
		}
		// a revoked grant to ws1 must not appear
		revoked, err := tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", TargetWorkspace: "ws1",
			Scope: "private", Permission: PermissionRead}, admin)
		if err != nil {
			return err
		}
		if _, err = tx.Revoke(ctx, revoked.ID, admin); err != nil {
			return err
		}
		// the target-owned collection holds m; a ws-3-owned collection also holds n, and
		// must not be reported (the read only reaches collections the target owns)
		if _, err = tx.AddToCollection(ctx, ws1col.ID, "m", admin); err != nil {
			return err
		}
		if _, err = tx.Grant(ctx, GrantInput{SourceWorkspace: "ws2", CollectionID: ws3col.ID,
			Scope: "global", Permission: PermissionRead}, admin); err != nil {
			return err
		}
		if _, err = tx.AddToCollection(ctx, ws3col.ID, "n", admin); err != nil {
			return err
		}
		if _, err = tx.SetApplicability(ctx, "m", "ws1", ApplicabilityVerifiedHere, admin); err != nil {
			return err
		}
		_, err = tx.SetApplicability(ctx, "n", "ws1", ApplicabilityForeignUnchecked, admin)
		return err
	})

	grants, err := s.SharedGrants(ctx, "ws1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, g := range grants {
		got[g.Scope+"|"+g.CollectionID] = true
	}
	if !got["global|"] || !got["global|"+ws1col.ID] {
		t.Fatalf("SharedGrants missed a live grant to the target: %+v", grants)
	}
	if got["private|"] {
		t.Fatalf("SharedGrants returned a revoked grant: %+v", grants)
	}

	cols, err := s.SharedCollectionsOf(ctx, "ws1", []string{"m", "n"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cols["m"], ws1col.ID) {
		t.Fatalf("SharedCollectionsOf missed the target-owned collection holding m: %+v", cols)
	}
	if len(cols["n"]) != 0 {
		t.Fatalf("SharedCollectionsOf returned a collection the target does not own: %+v", cols)
	}

	revs, err := s.SharedApplicability(ctx, "ws1", []string{"m", "n"})
	if err != nil {
		t.Fatal(err)
	}
	if rev, ok := revs["m"]; !ok || rev != 1 {
		t.Fatalf("SharedApplicability missed m's verified_here revision: %+v", revs)
	}
	if _, ok := revs["n"]; ok {
		t.Fatalf("SharedApplicability reported a foreign_unchecked row: %+v", revs)
	}
}
