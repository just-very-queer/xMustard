package govstore

import (
	"context"
	"fmt"
	"strings"
)

// Rank states: which part of a workspace a ranking view reads. Served is what recall
// returns by default; the others are opt-in views of the same entries.
const (
	RankServed     = "served"     // promoted, active, unexpired
	RankPending    = "pending"    // an active proposal awaiting verification
	RankSuperseded = "superseded" // once promoted, then replaced by a newer promoted entry
	RankExpired    = "expired"    // promoted and active, past its expiry
	RankMerged     = "merged"     // merged into another entry as its duplicate (kept, hidden)
)

// rankStateCases classify an entry into its rank state; ?1 is now. The conditions
// exclude each other, so a view ORs the ones it reads instead of evaluating the CASE
// per row. An entry matching none (rejected, retracted, archived, purged, or
// superseded before it was ever promoted) is never ranked: a pending or rejected
// proposal stays unverified text after a promoted entry replaces it. A merged entry may
// never have been verified (the duplicate_of verdicts that merge it replace approvals),
// so reading merged entries is a reviewer's read, like pending ones.
var rankStateCases = []struct{ state, when string }{
	{RankServed, `e.promoted = 1 AND e.lifecycle = 'active' AND (e.expires_at IS NULL OR e.expires_at > ?1)`},
	{RankExpired, `e.promoted = 1 AND e.lifecycle = 'active' AND e.expires_at <= ?1`},
	{RankPending, `e.promoted = 0 AND e.status = 'pending' AND e.lifecycle = 'active' AND (e.expires_at IS NULL OR e.expires_at > ?1)`},
	{RankSuperseded, `e.promoted = 1 AND e.lifecycle = 'superseded'`},
	{RankMerged, `e.lifecycle = 'merged'`},
}

// rankStateExpr is the SQL CASE that labels an entry with its rank state.
var rankStateExpr = func() string {
	var b strings.Builder
	b.WriteString("CASE")
	for _, c := range rankStateCases {
		fmt.Fprintf(&b, " WHEN %s THEN '%s'", c.when, c.state)
	}
	b.WriteString(" ELSE '' END")
	return b.String()
}()

// RankEntry is the lean head state recall ranks an entry on: no content, no vote rows,
// only what scoring and filtering read. ContentDigest names the served revision, so the
// caller can bind content it loads later to exactly the version it ranked.
type RankEntry struct {
	ID               string
	Title            string
	VerificationMode string
	UpdatedAt        string
	ContentDigest    string
	// Revision is the served revision the row was ranked at. A cross-workspace read
	// binds a foreign row's verified_here applicability to it without loading the entry
	// (WS-30e): a recheck of another revision is not authority for this text.
	Revision int64
	// State is the rank state (RankServed, RankPending, ...).
	State  string
	Status string
	Kind   string
	Topic  string
	Tier   string
	Tags   []string
	Author string
	// Scope and ScopeKey are the entry's derived memory scope and the key that
	// confines it (WS-29b). A reader is served a confined entry only inside that
	// key, so the filter needs both without loading the entry.
	Scope    string
	ScopeKey string
	// Workspace is the workspace the entry is stored in. It is the queried workspace
	// for an ordinary row and a foreign one only for a cross-workspace read (WS-30e),
	// which is how a caller labels a borrowed memory with its source.
	Workspace string
	// Applicability is the entry's standing in the QUERIED workspace when it is a
	// foreign shared entry (WS-30e): verified_here, foreign_unchecked or stale. It is
	// "" for the queried workspace's own entries, whose standing is their own.
	Applicability string
	// AuthorOwner is the owner recorded for the author at write time ("" for writes
	// that recorded none).
	AuthorOwner           string
	RequiredVerifications int
	SupersededBy          string
	// Approvals counts distinct principals approving the served revision in the
	// current vote epoch (any principal: a ranking signal, not a trust label).
	Approvals int
	// PeerApprovals leaves out the author and the open-mode identity, as promotion does.
	PeerApprovals int
	// ByCaller: the caller authored the entry. VotedByCaller: the caller cast a verdict
	// on the served revision in the current epoch.
	ByCaller      bool
	VotedByCaller bool
	// Helpful, Misleading and StaleHarm count the latest outcome of each principal on
	// the served revision (PAR-GOV-16).
	Helpful, Misleading, StaleHarm int
	// Paths are the entry's declared path anchors, in order.
	Paths []string
	// Baselined: at least one path anchor carries a drift baseline.
	Baselined bool
	// The bi-temporal interval (PAR-PROV-02: valid_from to invalidated_at, each with the
	// commit HEAD was at, "" when unknown) and the persisted drift flag (PAR-PROV-03).
	ValidFrom, ValidFromCommit, InvalidatedAt, InvalidatedCommit, ExpiresAt string
	NeedsReverify                                                           bool
	StaleSince                                                              string
}

// RankQuery selects a ranking view: the rank states to read and the caller the
// ByCaller and VotedByCaller flags are computed for.
type RankQuery struct {
	WorkspaceID string
	States      []string // default: served only
	Caller      string
	// ScopeKeys are the caller's own narrowing keys (WS-29b): a run-, session- or
	// directory-scoped entry is served only inside its key. Empty means the caller
	// named none, so no confined entry is served. The filter is in SQL rather than
	// in each caller, so a surface that ranks cannot forget it.
	ScopeDir, ScopeRunID, ScopeSessionID string
	// IncludeShared adds the caller's user-level (global) memories stored under OTHER
	// workspaces (WS-30e). It is off by default, so an unset query is the workspace-only
	// view it always was. A foreign entry is read only when all of: its scope is global
	// and keyed by the caller; a live grant names its scope from its workspace to the
	// queried one; and its applicability here is verified_here bound to its served
	// revision. There is deliberately NO argument naming a source workspace: the only
	// stores a read can bind are the queried one and the ones a grant names, so no
	// request field can point the query at another store.
	IncludeShared bool
}

// scopeWhere is the SQL predicate that keeps a scoped entry out of a ranking the caller's
// scope does not admit (WS-29b). It mirrors ScopesVisible: workspace (and an empty
// scope, for rows written before scopes existed) is always admitted; private, run,
// session and dir are the author's own and need the matching key; global is the
// author's in the workspace this read is bound to, and a global memory stored under
// ANOTHER workspace is not admitted here at all — it is sharedWhere's row, behind an
// explicit cross-workspace read (WS-30e); shared is never admitted, because nothing
// derives it.
//
// Every confined branch also carries the AUTHOR condition. A key alone is not authority:
// run, session and dir keys are shared vocabulary, so two principals can legitimately
// hold the same dir or the same run id, and admitting by key alone would serve one
// principal's entry to the other. This predicate is therefore the whole rule, not a
// pre-filter a caller is expected to strengthen (round 3, r3-4).
//
// The directory prefix is matched with GLOB, not LIKE: a dir key is a plain
// repo-relative path, and % and _ are ordinary characters in one, while LIKE reads
// both as wildcards. A memory confined to api_go would then be served for apiXgo,
// which the Go rule (ScopesVisible) refuses, so the two halves of the same rule
// disagreed (round 4, r4-3). GLOB's own metacharacters are * and ?, which a valid
// dir key cannot contain, so it needs no escaping.
const scopeWhere = `(
	e.scope IN ('', 'workspace')
	OR (e.scope = 'private' AND ?3 <> '' AND lower(e.scope_key) = ?3)
	OR (e.scope = 'global' AND ?3 <> '' AND lower(e.scope_key) = ?3)
	OR (e.scope = 'run' AND ?3 <> '' AND e.source_key = ?3 AND e.scope_key = ?5)
	OR (e.scope = 'session' AND ?3 <> '' AND e.source_key = ?3 AND e.scope_key = ?6)
	OR (e.scope = 'dir' AND ?3 <> '' AND e.source_key = ?3
		AND (?7 <> '' AND (?7 = e.scope_key OR ?7 GLOB e.scope_key || '/*')))
)`

// sharedWhere admits a FOREIGN, user-level memory only to a cross-workspace read that
// asked for one (WS-30e, PAR-SHARE-01/02). It is a separate disjunct from scopeWhere
// and deliberately narrower, because crossing a workspace boundary is the one thing
// the ordinary predicate never does. The rank-state filter is NOT part of this disjunct:
// Ranking wraps the whole admission in the requested states, so a foreign row is subject
// to them exactly as a local one is.
//
//   - only scope=global, keyed by the caller. A private, dir, run or session memory is
//     never shared; a global memory is user-level by construction, and its key is the
//     principal, so this can only ever serve the caller its own memory.
//   - a LIVE grant from the entry's workspace to this one, of the entry's own scope,
//     with a permission that admits a read. A revoked grant admits nothing, and a grant
//     names either a target workspace directly or a collection holding the entry. A
//     collection grant is addressed the way the store's own collection rule addresses one
//     (grantReachesCollection, ListCollectionMembers): the collection must be owned by
//     the queried workspace, and the grant must be addressed to it or to nobody. A row
//     that carries BOTH a target_workspace and a collection_id is a collection grant and
//     is judged by that rule alone, in this predicate and in the Go half alike — the two
//     halves must not disagree about which arm a row falls in.
//   - applicability verified_here in THIS workspace, bound to the entry's served
//     revision. A fact verified in one repo has no authority in another until it is
//     rechecked there, so foreign_unchecked and stale rows are not served even when a
//     grant names them, and a recheck of an older revision does not authorize the
//     current one.
//
// Nothing here writes: an admitted entry is a read the target workspace's ranking
// carries, and the entry stays in its own workspace's store.
const sharedWhere = `(
	e.workspace_id <> ?2
	AND e.scope = 'global' AND ?3 <> '' AND lower(e.scope_key) = ?3
	AND EXISTS (SELECT 1 FROM grants g
		WHERE g.source_workspace = e.workspace_id AND g.revoked_at IS NULL AND g.scope = e.scope
		AND g.permission IN ('ro', 'rw')
		AND (
			(g.collection_id IS NULL AND g.target_workspace = ?2)
			OR (g.collection_id IS NOT NULL AND (g.target_workspace = '' OR g.target_workspace = ?2) AND EXISTS (
				SELECT 1 FROM collections c JOIN collection_members m ON m.collection_id = c.id
				WHERE c.id = g.collection_id AND c.owner_workspace = ?2 AND m.entry_id = e.id))))
	AND EXISTS (SELECT 1 FROM applicability ap
		WHERE ap.entry_id = e.id AND ap.target_workspace = ?2
		AND ap.state = 'verified_here' AND ap.revision = e.revision)
)`

// RankingReader reads the ranking view of a workspace.
type RankingReader interface {
	// ServedRanking returns every served entry of the workspace in insertion order.
	ServedRanking(ctx context.Context, workspaceID string) ([]RankEntry, error)
	// Ranking returns the entries in q's rank states in insertion order, in four
	// queries whatever the entry count.
	Ranking(ctx context.Context, q RankQuery) ([]RankEntry, error)
}

// ServedRanking is Ranking over the served state.
func (r *reader) ServedRanking(ctx context.Context, workspaceID string) ([]RankEntry, error) {
	return r.Ranking(ctx, RankQuery{WorkspaceID: workspaceID})
}

// Ranking reads the ranking view: the lean entry columns, the vote and outcome counts
// grouped in SQL, and the path anchors with their baseline flags.
func (r *reader) Ranking(ctx context.Context, q RankQuery) ([]RankEntry, error) {
	if err := validID("workspace", q.WorkspaceID); err != nil {
		return nil, err
	}
	states := q.States
	if len(states) == 0 {
		states = []string{RankServed}
	}
	// the conditions are spliced into SQL, so only the fixed states pass
	whens := make([]string, len(states))
	for i, s := range states {
		when, ok := rankStateWhen(s)
		if !ok {
			return nil, fmt.Errorf("%w: rank state %q", ErrInvalid, s)
		}
		whens[i] = "(" + when + ")"
	}
	// ?1 now, ?2 workspace, ?3 caller key, ?4 open-mode identity, ?5 run, ?6 session,
	// ?7 dir. SQLite counts parameters up to the highest index a statement uses, so
	// every one of the four queries passes the same seven arguments: the shared branch
	// names none of them, and the outcome and anchor queries reuse the same where.
	admit := "e.workspace_id = ?2 AND " + scopeWhere
	args := []any{r.nowText(), q.WorkspaceID, principalKey(q.Caller), OpenModeIdentity,
		q.ScopeRunID, q.ScopeSessionID, q.ScopeDir}
	if q.IncludeShared {
		// A cross-workspace read is an opt-in mode (WS-30e): its disjunct is added here and
		// nowhere else, so a query that does not set IncludeShared is byte-for-byte the
		// workspace-only view it was, and a shared entry can never arrive in one.
		//
		// The whole OR is parenthesised. Without it the predicate reads
		// `(states) AND (local) OR (shared)`, and SQL binds AND before OR, so a foreign
		// row would escape the rank-state filter: a retracted, rejected, archived,
		// expired or still-pending shared entry would be served under the default
		// status=promoted. The rank-state filter applies to BOTH branches, so the shared
		// arm is one operand of the admission decision, never a sibling of it.
		admit = "((" + admit + ") OR " + sharedWhere + ")"
	}
	where := `(` + strings.Join(whens, " OR ") + `) AND ` + admit
	rows, err := r.query(ctx, `SELECT e.id, e.title, e.verification_mode, e.updated_at, e.content_digest, e.revision,
		`+rankStateExpr+`, e.status, e.kind, e.topic, e.tier, e.tags, e.source, e.source_owner, e.required_verifications,
		coalesce(e.superseded_by, ''), e.source_key = ?3 AND ?3 <> '',
		coalesce(e.valid_from, ''), e.valid_from_commit, coalesce(e.invalidated_at, ''), e.invalidated_commit,
		e.needs_reverify, coalesce(e.stale_since, ''), coalesce(e.expires_at, ''), e.scope, coalesce(e.scope_key, ''),
		e.workspace_id, CASE WHEN e.workspace_id = ?2 THEN '' ELSE coalesce((SELECT ap.state FROM applicability ap
			WHERE ap.entry_id = e.id AND ap.target_workspace = ?2
			AND ap.state = 'verified_here' AND ap.revision = e.revision), '') END
		FROM entries e WHERE `+where+` ORDER BY e.pk`, args...)
	if err != nil {
		return nil, err
	}
	var out []RankEntry
	index := map[string]int{}
	var e RankEntry
	var tags string
	err = eachRow(rows, func() {
		index[e.ID] = len(out)
		out = append(out, e)
	}, func() error {
		e = RankEntry{}
		if err := rows.Scan(&e.ID, &e.Title, &e.VerificationMode, &e.UpdatedAt, &e.ContentDigest, &e.Revision, &e.State,
			&e.Status, &e.Kind, &e.Topic, &e.Tier, &tags, &e.Author, &e.AuthorOwner, &e.RequiredVerifications, &e.SupersededBy, &e.ByCaller,
			&e.ValidFrom, &e.ValidFromCommit, &e.InvalidatedAt, &e.InvalidatedCommit, &e.NeedsReverify, &e.StaleSince, &e.ExpiresAt,
			&e.Scope, &e.ScopeKey, &e.Workspace, &e.Applicability); err != nil {
			return err
		}
		return decodeJSONColumn(tags, &e.Tags)
	})
	if err != nil {
		return nil, err
	}
	var id string
	var approvals, peers int
	var voted bool
	rows, err = r.query(ctx, `SELECT v.entry_id, coalesce(sum(v.verdict = 'approve'), 0),
		coalesce(sum(v.verdict = 'approve' AND v.principal_key NOT IN (e.source_key, ?4)), 0),
		coalesce(max(v.principal_key = ?3), 0)
		FROM votes v JOIN entries e ON e.id = v.entry_id AND v.revision = e.revision AND v.epoch = e.vote_epoch
		WHERE `+where+` GROUP BY v.entry_id`, args...)
	if err != nil {
		return nil, err
	}
	if err := eachRow(rows, func() {
		if i, ok := index[id]; ok {
			out[i].Approvals, out[i].PeerApprovals, out[i].VotedByCaller = approvals, peers, voted
		}
	}, func() error { return rows.Scan(&id, &approvals, &peers, &voted) }); err != nil {
		return nil, err
	}
	var helpful, misleading, harm int
	// The outcome and anchor queries below filter on the same `where`, so they pass the
	// full argument list: an outcome count or a declared path of an entry the caller's
	// scope does not admit is itself a disclosure, and truncating the arguments to
	// ?1..?2 would both skip that filter and leave SQLite missing a named parameter.
	rows, err = r.query(ctx, `SELECT o.entry_id, coalesce(sum(o.outcome = 'helpful'), 0),
		coalesce(sum(o.outcome = 'misleading'), 0), coalesce(sum(o.outcome = 'stale_harm'), 0)
		FROM outcomes o JOIN entries e ON e.id = o.entry_id AND o.revision = e.revision
		WHERE `+where+` GROUP BY o.entry_id`, args...)
	if err != nil {
		return nil, err
	}
	if err := eachRow(rows, func() {
		if i, ok := index[id]; ok {
			out[i].Helpful, out[i].Misleading, out[i].StaleHarm = helpful, misleading, harm
		}
	}, func() error { return rows.Scan(&id, &helpful, &misleading, &harm) }); err != nil {
		return nil, err
	}
	var value string
	var declared, baselined bool
	rows, err = r.query(ctx, `SELECT a.entry_id, a.value, a.declared, a.baseline_state <> 'none'
		FROM anchors a JOIN entries e ON e.id = a.entry_id
		WHERE `+where+` AND a.kind = 'path' ORDER BY a.entry_id, a.ordinal, a.pk`, args...)
	if err != nil {
		return nil, err
	}
	if err := eachRow(rows, func() {
		i, ok := index[id]
		if !ok {
			return
		}
		if declared {
			out[i].Paths = append(out[i].Paths, value)
		}
		out[i].Baselined = out[i].Baselined || baselined
	}, func() error { return rows.Scan(&id, &value, &declared, &baselined) }); err != nil {
		return nil, err
	}
	return out, nil
}

// rankStateWhen is the condition that selects state, or false for an unknown state.
func rankStateWhen(state string) (string, bool) {
	for _, c := range rankStateCases {
		if c.state == state {
			return c.when, true
		}
	}
	return "", false
}

// eachRow scans every row and hands it to use, then closes. A failed step is reported
// instead of a partial result.
func eachRow(rows *resultRows, use func(), scan func() error) error {
	for rows.Next() {
		if err := scan(); err != nil {
			rows.Close()
			return err
		}
		use()
	}
	return closeRows(rows)
}

// closeRows reports a failed step instead of a partial result, then closes.
func closeRows(rows *resultRows) error {
	err := rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return err
}
