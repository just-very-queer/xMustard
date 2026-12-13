package workspaceops

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"xmustard/api-go/internal/govstore"
)

// Cross-workspace shared memory (WS-30e, PAR-SHARE-01/02). A global memory belongs to
// one principal across every workspace it may reach, but the ordinary read path is
// confined to the queried workspace: govstore's scopeWhere admits global by key only
// inside that workspace, because crossing a workspace boundary is the one thing a
// plain recall must never do. This read makes that crossing explicit and narrow.
//
// A foreign entry is served only when ALL of these hold, and each condition is
// enforced twice — once in govstore's shared branch and again here before the entry is
// rendered — so a bug or a bypass on either side alone cannot leak:
//
//   - its scope is global and keyed by the caller, so a read can only ever reach the
//     caller's OWN user-level memory. A private, dir, run or session memory is never
//     shared, whoever grants it;
//   - a live grant names its scope from the entry's workspace to the queried one, with
//     a read permission. A revoked grant admits nothing, and the grant names either
//     this target workspace directly or a collection that holds the entry;
//   - its applicability in the queried workspace is verified_here, bound to the entry's
//     SERVED revision, so a fact verified in one repo has no authority in another until
//     it is rechecked there, and a recheck of an older revision does not authorize the
//     current text.

// sharedRead is one cross-workspace read: the target workspace and the caller whose
// global memory is reachable. It is built from the authenticated request, never from a
// payload field, so no client can name another principal's namespace or another
// target store. states are the rank states the read asked for: the SQL predicate
// already applies them to both branches, and the Go half applies them again.
type sharedRead struct {
	target string
	caller string
	states []string
}

// enabled reports whether the read may cross a workspace boundary at all.
func (s sharedRead) enabled() bool {
	return strings.TrimSpace(s.target) != "" && strings.TrimSpace(s.caller) != "" && !IsOpenModeIdentity(s.caller)
}

// sharedVisible keeps the entries of a ranking that this read may render: the target
// workspace's own rows untouched, and a foreign row only when the batched evidence
// re-checks it against the store's own grant and applicability records.
//
// The re-check runs INSIDE the recall's view, after the store's SQL branch, so it is an
// INDEPENDENT restatement of the same rule in Go rather than a guard against concurrent
// change: both halves read the one snapshot, so the check can never observe a different
// state than the SQL did, and it only catches a divergence between the two
// implementations (a bug in sharedWhere, or a branch one side gained that the other did
// not). The window in which standing can really move is elsewhere: between rankRecall's
// view and loadCandidates' second view, a grant revoked or an applicability row moved to
// stale in that gap is still served for this call. That is accepted here (recall is a
// point-in-time read and the next call fails closed); the check below does not close it.
//
// It reads the store in a bounded number of queries whatever the foreign row count: the
// target's live grants, the target-owned collections each foreign row is in, and each
// foreign row's verified_here revision are one batched query apiece (SharedGrants,
// SharedCollectionsOf, SharedApplicability), so a recall is not O(foreign rows) round
// trips on the path AGENTS.md asks to keep bounded.
func sharedVisible(ctx context.Context, r govstore.Reader, s sharedRead, ranked []govstore.RankEntry) ([]govstore.RankEntry, error) {
	if !s.enabled() {
		for _, e := range ranked {
			if e.Workspace != "" && e.Workspace != s.target {
				return nil, fmt.Errorf("include_shared needs a named principal: %w", ErrInvalidInput)
			}
		}
		return ranked, nil
	}
	ids := make([]string, 0, len(ranked))
	for _, e := range ranked {
		if e.Workspace != "" && e.Workspace != s.target {
			ids = append(ids, e.ID)
		}
	}
	checks, err := loadSharedChecks(ctx, r, s, ids)
	if err != nil {
		return nil, err
	}
	out := make([]govstore.RankEntry, 0, len(ranked))
	for _, e := range ranked {
		if e.Workspace == "" || e.Workspace == s.target {
			out = append(out, e)
			continue
		}
		if checks.admits(e) {
			out = append(out, e)
		}
	}
	return out, nil
}

// sharedChecks is the batched evidence sharedVisible decides on: the read it re-checks
// for and the target's live grants, the target-owned collections each foreign row is
// in, and each foreign row's verified_here revision in the target.
type sharedChecks struct {
	read        sharedRead
	grants      []govstore.SharedGrant
	collections map[string][]string // entry id -> target-owned collection ids holding it
	revisions   map[string]int64    // entry id -> revision verified_here authorizes
}

// loadSharedChecks reads the evidence for entryIDs in three queries (a fourth per 400
// ids past the in-clause bound), never one per row.
func loadSharedChecks(ctx context.Context, r govstore.Reader, s sharedRead, entryIDs []string) (sharedChecks, error) {
	checks := sharedChecks{read: s}
	var err error
	if checks.grants, err = r.SharedGrants(ctx, s.target); err != nil {
		return sharedChecks{}, err
	}
	if len(entryIDs) == 0 {
		return checks, nil
	}
	if checks.collections, err = r.SharedCollectionsOf(ctx, s.target, entryIDs); err != nil {
		return sharedChecks{}, err
	}
	if checks.revisions, err = r.SharedApplicability(ctx, s.target, entryIDs); err != nil {
		return sharedChecks{}, err
	}
	return checks, nil
}

// admits re-checks one foreign ranked entry against the batched evidence. It is the
// independent restatement of govstore's sharedWhere in Go and must agree with it row
// for row.
func (c sharedChecks) admits(entry govstore.RankEntry) bool {
	// The rank state is checked HERE as well as in SQL. The SQL where puts this arm
	// inside the rank-state filter; this is the restatement that catches a divergence
	// between the two halves (the round-3 bug: an unparenthesised OR let a foreign row
	// past the state filter). A foreign row the read did not ask for is not authority
	// even when a grant names it.
	if len(c.read.states) > 0 && !slices.Contains(c.read.states, entry.State) {
		return false
	}
	if entry.Scope != ScopeGlobal || !samePrincipal(entry.ScopeKey, c.read.caller) {
		return false
	}
	if !c.granted(entry) {
		return false
	}
	rev, ok := c.revisions[entry.ID]
	return ok && rev == entry.Revision
}

// granted reports whether a live grant names entry's scope from its workspace to the
// target, following the store's own collection rule: a DIRECT grant (collection_id NULL)
// admits only the workspace it names; a COLLECTION grant (collection_id set, with or
// without a target_workspace) admits an entry only when the collection is owned by the
// target, the grant is addressed to the target or to nobody, and the collection holds
// the entry. A row carrying both a target and a collection is judged by the collection
// arm alone — the SQL arm says the same.
func (c sharedChecks) granted(entry govstore.RankEntry) bool {
	holding := map[string]bool{}
	for _, id := range c.collections[entry.ID] {
		holding[id] = true
	}
	for _, g := range c.grants {
		if g.SourceWorkspace != entry.Workspace || g.Scope != entry.Scope ||
			(g.Permission != govstore.PermissionRead && g.Permission != govstore.PermissionReadWrite) {
			continue
		}
		if strings.TrimSpace(g.CollectionID) == "" {
			if g.TargetWorkspace == c.read.target {
				return true
			}
			continue
		}
		if !holding[g.CollectionID] {
			continue
		}
		if g.TargetWorkspace == "" || g.TargetWorkspace == c.read.target {
			return true
		}
	}
	return false
}

// ShareMemory is the operator's side of a cross-workspace read: it records one memory's
// standing in a target workspace and, on request, the grant that lets the caller's
// global memory cross there at all (PAR-SHARE-02). It is additive and idempotent — a
// repeated sharing call re-affirms the same standing and returns the same grant — and
// it is the ONLY way a grant or an applicability row is written, so a client can never
// conjure one through recall.
//
// A caller shares only with a target it can reach: ShareRequest.Source is the memory's
// own workspace and SourceWorkspace is not a request field, so a share cannot move a
// memory between stores. The grant is written for the memory's OWN scope (a private or
// run memory can never be shared, because the read's shared branch admits only global).
func ShareMemory(ctx context.Context, dataDir string, req ShareRequest, actor ContextActor) (ShareResult, error) {
	if err := validateSafeID("workspace", req.TargetWorkspace); err != nil {
		return ShareResult{}, err
	}
	if err := validateSafeID("entry", req.EntryID); err != nil {
		return ShareResult{}, err
	}
	if req.State != "" && req.State != govstore.ApplicabilityVerifiedHere &&
		req.State != govstore.ApplicabilityForeignUnchecked && req.State != govstore.ApplicabilityStale {
		return ShareResult{}, fmt.Errorf("applicability state %q is not one of %s: %w", req.State,
			strings.Join([]string{govstore.ApplicabilityVerifiedHere, govstore.ApplicabilityForeignUnchecked, govstore.ApplicabilityStale}, ", "), ErrInvalidInput)
	}
	who := strings.TrimSpace(actor.ID)
	if who == "" || IsOpenModeIdentity(who) {
		return ShareResult{}, fmt.Errorf("sharing needs a named principal: %w", ErrInvalidInput)
	}
	out := ShareResult{}
	err := memoryUpdate(ctx, dataDir, req.TargetWorkspace, func(tx govstore.Tx) error {
		e, err := tx.GetEntry(ctx, req.EntryID)
		if err != nil {
			return err
		}
		out.SourceWorkspace, out.Scope = e.WorkspaceID, e.Scope
		if e.WorkspaceID == req.TargetWorkspace {
			return Forbidden("a memory is already in that workspace; sharing is between workspaces")
		}
		if e.Scope != ScopeGlobal {
			return Forbidden("only a global (user-level) memory can be shared across workspaces")
		}
		if req.Grant {
			g, err := tx.Grant(ctx, govstore.GrantInput{SourceWorkspace: e.WorkspaceID,
				TargetWorkspace: req.TargetWorkspace, Scope: e.Scope, Permission: govstore.PermissionRead},
				govstore.Actor{Principal: who})
			if err != nil {
				return err
			}
			out.Grant = &g
		}
		if req.State != "" {
			a, err := tx.SetApplicability(ctx, e.ID, req.TargetWorkspace, req.State,
				govstore.Actor{Principal: who})
			if err != nil {
				return err
			}
			out.Applicability = &a
		}
		return nil
	})
	if err != nil {
		return ShareResult{}, mapStoreErr(err)
	}
	return out, nil
}

// ShareRequest shares one memory into one target workspace. Grant asks for the read
// grant that lets it cross; State records its standing there (verified_here is what the
// read actually serves). Both are optional; a share that asks for neither just reports
// the memory's scope, which is how a caller learns what it may share.
//
// TargetWorkspace always comes from the route's path, and SourceWorkspace is never a
// field at all: a share cannot move a memory between stores. The struct is still decoded
// from the request body (requireWellFormedJSON over this type), so TargetWorkspace's
// json tag would let a body carry one — harmless, because the handler overwrites it with
// the path value before ShareMemory runs, but it contradicts the rule that the target is
// not a request field. The field is `json:"-"`, so a body's target_workspace is ignored
// by decoding rather than accepted and discarded.
type ShareRequest struct {
	TargetWorkspace string `json:"-"`
	EntryID         string `json:"entry_id"`
	Grant           bool   `json:"grant"`
	State           string `json:"state"`
}

// ShareResult reports what sharing did: the memory's own workspace and scope, plus the
// grant and applicability row it wrote, when it wrote them.
type ShareResult struct {
	SourceWorkspace string                  `json:"source_workspace"`
	Scope           string                  `json:"scope"`
	Grant           *govstore.Grant         `json:"grant,omitempty"`
	Applicability   *govstore.Applicability `json:"applicability,omitempty"`
}
