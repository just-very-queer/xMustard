package govstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

// Grant permissions.
const (
	PermissionRead      = "ro"
	PermissionReadWrite = "rw"
)

// Applicability of a shared entry in a target workspace (PAR-SHARE-02). A fact
// verified in repo A has no authority in repo B until rechecked there.
const (
	ApplicabilityVerifiedHere     = "verified_here"
	ApplicabilityForeignUnchecked = "foreign_unchecked"
	ApplicabilityStale            = "stale"
)

var validApplicability = set(ApplicabilityVerifiedHere, ApplicabilityForeignUnchecked, ApplicabilityStale)

// Collection is a named set of shared memories with its own policy.
type Collection struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	OwnerWorkspace string            `json:"owner_workspace"`
	Policy         map[string]string `json:"policy,omitempty"`
	CreatedBy      string            `json:"created_by"`
	CreatedAt      string            `json:"created_at"`
}

// CollectionInput creates a collection. ID "" generates one.
type CollectionInput struct {
	ID             string
	Name           string
	OwnerWorkspace string
	Policy         map[string]string
}

// Grant lets a target workspace (or a collection) read or write a source workspace's
// memories of one scope. Revoked grants stay as history.
type Grant struct {
	ID              string `json:"id"`
	SourceWorkspace string `json:"source_workspace"`
	TargetWorkspace string `json:"target_workspace,omitempty"`
	CollectionID    string `json:"collection_id,omitempty"`
	Scope           string `json:"scope"`
	Permission      string `json:"permission"`
	GrantedBy       string `json:"granted_by"`
	GrantedAt       string `json:"granted_at"`
	RevokedBy       string `json:"revoked_by,omitempty"`
	RevokedAt       string `json:"revoked_at,omitempty"`
}

// GrantInput requests a grant. At most one active grant exists per (source, target,
// collection, scope); asking for the same one again returns it, and asking for a
// different permission is a conflict (revoke first).
type GrantInput struct {
	SourceWorkspace string
	TargetWorkspace string
	CollectionID    string
	Scope           string // default "workspace"
	Permission      string // ro | rw
}

// GrantFilter lists grants by source, target or collection.
type GrantFilter struct {
	SourceWorkspace string
	TargetWorkspace string
	CollectionID    string
	IncludeRevoked  bool
	Limit           int
}

// Applicability is the standing of one entry in one target workspace.
type Applicability struct {
	EntryID         string `json:"entry_id"`
	TargetWorkspace string `json:"target_workspace"`
	State           string `json:"state"`
	Revision        int64  `json:"revision"`
	CheckedBy       string `json:"checked_by,omitempty"`
	CheckedAt       string `json:"checked_at"`
}

// CollectionMember is one entry a collection holds (migration 5). Seq is the
// membership's own order within the collection, so a re-add moves the entry to the end
// rather than leaving it where it first appeared.
type CollectionMember struct {
	CollectionID string `json:"collection_id"`
	EntryID      string `json:"entry_id"`
	AddedBy      string `json:"added_by"`
	AddedAt      string `json:"added_at"`
	Seq          int64  `json:"seq"`
}

// CollectionMemberFilter pages through a collection's members, oldest membership first.
// AfterSeq is the seq of the last member of the previous call, so every member stays
// reachable while each read stays bounded.
type CollectionMemberFilter struct {
	CollectionID string
	AfterSeq     int64
	Limit        int
}

// CollectionFilter pages through the collections holding an entry. AfterID is the last
// collection id of the previous call.
type CollectionFilter struct {
	AfterID string
	Limit   int
}

// CollectionMemberResult reports whether an Add or Remove inserted or deleted the row.
// A re-add reports Created false but is not a no-op: it moves the membership to the end
// of the collection's order and writes an event, so Created answers "did this row
// exist", not "did anything change".
type CollectionMemberResult struct {
	CollectionID string `json:"collection_id"`
	EntryID      string `json:"entry_id"`
	Created      bool   `json:"created,omitempty"`
	Removed      bool   `json:"removed,omitempty"`
}

// GrantReader reads collections, grants, membership and applicability.
type GrantReader interface {
	GetCollection(ctx context.Context, id string) (Collection, error)
	ListGrants(ctx context.Context, f GrantFilter) ([]Grant, error)
	ListCollectionMembers(ctx context.Context, f CollectionMemberFilter) ([]CollectionMember, error)
	ListEntryCollections(ctx context.Context, entryID string, f CollectionFilter) ([]string, error)
	ListApplicability(ctx context.Context, entryID string) ([]Applicability, error)
	// SharedGrants, SharedCollectionsOf and SharedApplicability are the batched reads a
	// cross-workspace recall uses (WS-30e): one query each for a whole ranking, instead
	// of a grant, collection and applicability read per foreign row.
	SharedGrants(ctx context.Context, target string) ([]SharedGrant, error)
	SharedCollectionsOf(ctx context.Context, owner string, entryIDs []string) (map[string][]string, error)
	SharedApplicability(ctx context.Context, target string, entryIDs []string) (map[string]int64, error)
}

// GrantWriter writes collections, grants, membership and applicability.
type GrantWriter interface {
	CreateCollection(ctx context.Context, in CollectionInput, actor Actor) (Collection, error)
	AddToCollection(ctx context.Context, collectionID, entryID string, actor Actor) (CollectionMemberResult, error)
	RemoveFromCollection(ctx context.Context, collectionID, entryID string, actor Actor) (CollectionMemberResult, error)
	Grant(ctx context.Context, in GrantInput, actor Actor) (Grant, error)
	Revoke(ctx context.Context, grantID string, actor Actor) (Grant, error)
	SetApplicability(ctx context.Context, entryID, targetWorkspace, state string, actor Actor) (Applicability, error)
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("govstore: crypto/rand: %v", err))
	}
	return prefix + hex.EncodeToString(b[:])
}

// GetCollection returns one collection.
func (r *reader) GetCollection(ctx context.Context, id string) (Collection, error) {
	var c Collection
	var policy string
	err := r.queryRow(ctx, `SELECT id, name, owner_workspace, policy, created_by, created_at FROM collections WHERE id = ?`, id).
		Scan(&c.ID, &c.Name, &c.OwnerWorkspace, &policy, &c.CreatedBy, &c.CreatedAt)
	if err != nil {
		return Collection{}, fmt.Errorf("collection %s: %w", id, err)
	}
	if err := decodeJSONColumn(policy, &c.Policy); err != nil {
		return Collection{}, err
	}
	if len(c.Policy) == 0 {
		c.Policy = nil
	}
	return c, nil
}

const grantCols = `id, source_workspace, target_workspace, coalesce(collection_id, ''), scope, permission, granted_by,
	granted_at, revoked_by, coalesce(revoked_at, '')`

func scanGrant(s scanner) (Grant, error) {
	var g Grant
	err := s.Scan(&g.ID, &g.SourceWorkspace, &g.TargetWorkspace, &g.CollectionID, &g.Scope, &g.Permission, &g.GrantedBy,
		&g.GrantedAt, &g.RevokedBy, &g.RevokedAt)
	return g, err
}

// ListGrants returns grants matching every non-empty field of f.
func (r *reader) ListGrants(ctx context.Context, f GrantFilter) ([]Grant, error) {
	var where []string
	var args []any
	for _, c := range []struct{ col, val string }{
		{"source_workspace", f.SourceWorkspace}, {"target_workspace", f.TargetWorkspace}, {"collection_id", f.CollectionID},
	} {
		if c.val != "" {
			where = append(where, c.col+" = ?")
			args = append(args, c.val)
		}
	}
	if len(where) == 0 {
		return nil, fmt.Errorf("%w: ListGrants needs a source, target or collection", ErrInvalid)
	}
	if !f.IncludeRevoked {
		where = append(where, "revoked_at IS NULL")
	}
	args = append(args, clampLimit(f.Limit))
	rows, err := r.query(ctx, "SELECT "+grantCols+" FROM grants WHERE "+strings.Join(where, " AND ")+" ORDER BY pk LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListApplicability returns an entry's standing in each target workspace.
func (r *reader) ListApplicability(ctx context.Context, entryID string) ([]Applicability, error) {
	rows, err := r.query(ctx, `SELECT entry_id, target_workspace, state, revision, checked_by, checked_at FROM applicability
		WHERE entry_id = ? ORDER BY target_workspace LIMIT ?`, entryID, maxListLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Applicability
	for rows.Next() {
		var a Applicability
		if err := rows.Scan(&a.EntryID, &a.TargetWorkspace, &a.State, &a.Revision, &a.CheckedBy, &a.CheckedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SharedGrant is one live grant a cross-workspace read consults, reduced to the columns
// the read decides on. It is the batched form of ListGrants for one target workspace:
// the source, the scope, the permission and the row's one addressing arm.
type SharedGrant struct {
	SourceWorkspace string
	TargetWorkspace string
	CollectionID    string
	Scope           string
	Permission      string
}

// SharedGrants returns every LIVE grant addressed to target, directly or through a
// collection, in one query. It is the whole grant set a cross-workspace read needs: a
// direct grant names target, and a collection grant either names target or names
// nobody, so a grant to another workspace never matters here. Revoked grants are
// excluded, exactly as ListGrants excludes them by default.
func (r *reader) SharedGrants(ctx context.Context, target string) ([]SharedGrant, error) {
	if err := validID("workspace", target); err != nil {
		return nil, err
	}
	rows, err := r.query(ctx, `SELECT source_workspace, target_workspace, coalesce(collection_id, ''), scope, permission
		FROM grants WHERE revoked_at IS NULL AND permission IN (?, ?) AND (target_workspace = ? OR target_workspace = '')
		ORDER BY pk LIMIT ?`, PermissionRead, PermissionReadWrite, target, maxListLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SharedGrant
	for rows.Next() {
		var g SharedGrant
		if err := rows.Scan(&g.SourceWorkspace, &g.TargetWorkspace, &g.CollectionID, &g.Scope, &g.Permission); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SharedCollectionsOf returns, for each entry id, the collections held by owner that
// hold it, in one query bounded by maxInArgs ids per statement. It is the batched form
// of ListEntryCollections restricted to the reading workspace's own collections, which
// is the only arm a collection grant can reach.
func (r *reader) SharedCollectionsOf(ctx context.Context, owner string, entryIDs []string) (map[string][]string, error) {
	if err := validID("workspace", owner); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for start := 0; start < len(entryIDs); start += maxInArgs {
		chunk := entryIDs[start:min(start+maxInArgs, len(entryIDs))]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, owner)
		for _, id := range chunk {
			args = append(args, id)
		}
		args = append(args, LifecyclePurged)
		rows, err := r.query(ctx, `SELECT m.entry_id, m.collection_id FROM collection_members m
			JOIN entries e ON e.id = m.entry_id JOIN collections c ON c.id = m.collection_id
			WHERE c.owner_workspace = ? AND m.entry_id IN (`+placeholders(len(chunk))+`) AND e.lifecycle <> ?
			ORDER BY m.entry_id, m.collection_id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var entryID, collectionID string
			if err := rows.Scan(&entryID, &collectionID); err != nil {
				rows.Close()
				return nil, err
			}
			out[entryID] = append(out[entryID], collectionID)
		}
		if err := closeRows(rows); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SharedApplicability returns, for each entry id, the revision its verified_here
// applicability in target authorizes, in one query bounded by maxInArgs ids per
// statement. An entry absent from the map has no verified_here row in target.
func (r *reader) SharedApplicability(ctx context.Context, target string, entryIDs []string) (map[string]int64, error) {
	if err := validID("workspace", target); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for start := 0; start < len(entryIDs); start += maxInArgs {
		chunk := entryIDs[start:min(start+maxInArgs, len(entryIDs))]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, target, ApplicabilityVerifiedHere)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := r.query(ctx, `SELECT entry_id, revision FROM applicability
			WHERE target_workspace = ? AND state = ? AND entry_id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var entryID string
			var rev int64
			if err := rows.Scan(&entryID, &rev); err != nil {
				rows.Close()
				return nil, err
			}
			out[entryID] = rev
		}
		if err := closeRows(rows); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CreateCollection creates a shared collection owned by a workspace.
func (t *txn) CreateCollection(ctx context.Context, in CollectionInput, actor Actor) (Collection, error) {
	if err := actor.validate(); err != nil {
		return Collection{}, err
	}
	id := in.ID
	if id == "" {
		id = newID("col_")
	}
	if err := validID("collection", id); err != nil {
		return Collection{}, err
	}
	if err := validID("workspace", in.OwnerWorkspace); err != nil {
		return Collection{}, err
	}
	if strings.TrimSpace(in.Name) == "" || validName("name", in.Name) != nil {
		return Collection{}, fmt.Errorf("%w: collection name %q", ErrInvalid, in.Name)
	}
	if err := validateMetadata(in.Policy); err != nil {
		return Collection{}, err
	}
	policy, err := encodeMap(in.Policy)
	if err != nil {
		return Collection{}, err
	}
	if _, err := t.exec(ctx, `INSERT INTO collections (id, name, owner_workspace, policy, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, id, strings.TrimSpace(in.Name), in.OwnerWorkspace, policy,
		strings.TrimSpace(actor.Principal), t.nowText()); err != nil {
		return Collection{}, err
	}
	if err := t.appendEvent(ctx, actor, eventRow{
		WorkspaceID: in.OwnerWorkspace, Type: EventCollection, Data: map[string]any{"collection_id": id, "name": in.Name},
	}); err != nil {
		return Collection{}, err
	}
	return t.GetCollection(ctx, id)
}

// AddToCollection puts an entry in a collection. Both names are checked first, so a
// membership never names a collection or an entry that is not there. Re-adding an
// entry already in the collection is not an error: it moves the membership to the end
// and reports Created false, so a caller replaying a collection converges.
func (t *txn) AddToCollection(ctx context.Context, collectionID, entryID string, actor Actor) (CollectionMemberResult, error) {
	if err := actor.validate(); err != nil {
		return CollectionMemberResult{}, err
	}
	col, err := t.GetCollection(ctx, collectionID)
	if err != nil {
		return CollectionMemberResult{}, fmt.Errorf("collection %s: %w", collectionID, err)
	}
	entry, err := t.liveEntry(ctx, entryID)
	if err != nil {
		return CollectionMemberResult{}, err
	}
	// A collection holds its owner's memories, and the memories of any workspace that
	// has granted this collection to it: sharing is the point of a collection, so the
	// cross-workspace case is the normal one and not a leak. The grant must name this
	// collection and be addressed to this collection's owner (or to nobody in
	// particular); a grant from the same workspace to some other target says nothing
	// about this collection and must not satisfy the check.
	if entry.WorkspaceID != col.OwnerWorkspace && !t.grantReachesCollection(ctx, collectionID, col.OwnerWorkspace, entry.WorkspaceID) {
		return CollectionMemberResult{}, fmt.Errorf("%w: entry %s is in %s, which has no grant to %s naming collection %s",
			ErrInvalid, entryID, entry.WorkspaceID, col.OwnerWorkspace, collectionID)
	}
	// rowsAffected counts an upsert's update as a write too, so whether the membership
	// was already there is read rather than inferred from the write.
	var n int
	if err := t.queryRow(ctx, "SELECT count(*) FROM collection_members WHERE collection_id = ? AND entry_id = ?",
		collectionID, entryID).Scan(&n); err != nil {
		return CollectionMemberResult{}, err
	}
	created := n == 0
	principal := strings.TrimSpace(actor.Principal)
	// The membership's order is the history's seq, which the append below allocates and
	// which never repeats even when the member holding the highest seq is removed: a
	// per-collection max(seq) over the live rows would reuse the number and a caller
	// paging with AfterSeq would never reach the entry added next.
	seq, err := t.insertEvent(ctx, actor, eventRow{
		WorkspaceID: col.OwnerWorkspace, EntryID: entryID, Type: EventCollectionMember, Revision: entry.Revision,
		Data: map[string]any{"collection_id": collectionID, "op": "add", "created": created},
	})
	if err != nil {
		return CollectionMemberResult{}, err
	}
	if _, err := t.exec(ctx, `INSERT INTO collection_members (collection_id, entry_id, added_by, added_at, seq)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (collection_id, entry_id) DO UPDATE SET
		added_by = excluded.added_by, added_at = excluded.added_at, seq = excluded.seq`,
		collectionID, entryID, principal, t.nowText(), seq); err != nil {
		return CollectionMemberResult{}, err
	}
	return CollectionMemberResult{CollectionID: collectionID, EntryID: entryID, Created: created}, nil
}

// RemoveFromCollection takes an entry out of a collection. Removing an entry that is
// not in it is not an error and reports Removed false.
//
// A purged entry's membership cannot be removed, and the store refuses it one layer
// down as well: the removal event carries data, and events_purged_no_text
// (schema.sql:264) aborts any insert naming a purged entry that carries a note or data.
// The guard here exists because the trigger does not: it leaves the caller a clear
// ErrInvalid instead of a SQL constraint message, and it makes the refusal independent
// of whether the caller passed a note. Without it the membership row of a purged entry
// would have no successful removal path at all.
func (t *txn) RemoveFromCollection(ctx context.Context, collectionID, entryID string, actor Actor) (CollectionMemberResult, error) {
	if err := actor.validate(); err != nil {
		return CollectionMemberResult{}, err
	}
	col, err := t.GetCollection(ctx, collectionID)
	if err != nil {
		return CollectionMemberResult{}, fmt.Errorf("collection %s: %w", collectionID, err)
	}
	entry, err := t.GetEntry(ctx, entryID)
	if err != nil {
		return CollectionMemberResult{}, err
	}
	if entry.Lifecycle == LifecyclePurged {
		return CollectionMemberResult{}, fmt.Errorf("%w: entry %s is purged; its membership is not written to", ErrInvalid, entryID)
	}
	res, err := t.exec(ctx, "DELETE FROM collection_members WHERE collection_id = ? AND entry_id = ?",
		collectionID, entryID)
	if err != nil {
		return CollectionMemberResult{}, err
	}
	removed := rowsAffected(res) > 0
	if !removed {
		return CollectionMemberResult{CollectionID: collectionID, EntryID: entryID}, nil
	}
	if err := t.appendEvent(ctx, actor, eventRow{
		WorkspaceID: col.OwnerWorkspace, EntryID: entryID, Type: EventCollectionMember,
		Data: map[string]any{"collection_id": collectionID, "op": "remove", "created": false},
	}); err != nil {
		return CollectionMemberResult{}, err
	}
	return CollectionMemberResult{CollectionID: collectionID, EntryID: entryID, Removed: true}, nil
}

// grantReachesCollection reports whether sourceWorkspace has an active grant that names
// collectionID and is addressed to the collection's owner workspace, or to nobody in
// particular. Both the write and the read use it, so a membership cannot be created
// through a grant that is revoked or aimed elsewhere and then still be readable.
func (r *reader) grantReachesCollection(ctx context.Context, collectionID, ownerWorkspace, sourceWorkspace string) bool {
	var n int
	if err := r.queryRow(ctx, `SELECT count(*) FROM grants
		WHERE collection_id = ? AND source_workspace = ? AND revoked_at IS NULL
		AND (target_workspace = '' OR target_workspace = ?)`,
		collectionID, sourceWorkspace, ownerWorkspace).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// ListCollectionMembers returns a collection's members, oldest membership first. The
// collection must exist, so a name that is not one is ErrNotFound rather than an empty
// list. A member is listed only while it is reachable: a purged entry is not a member
// (purge leaves a tombstone and the writer refuses it), and a member from another
// workspace is listed only while an active grant to this collection's owner still
// names it, so revoking a grant hides the membership as well as closing future writes.
// AfterSeq pages: the seq of the last member of the previous call.
func (r *reader) ListCollectionMembers(ctx context.Context, f CollectionMemberFilter) ([]CollectionMember, error) {
	col, err := r.GetCollection(ctx, f.CollectionID)
	if err != nil {
		return nil, fmt.Errorf("collection %s: %w", f.CollectionID, err)
	}
	rows, err := r.query(ctx, `SELECT m.collection_id, m.entry_id, m.added_by, m.added_at, m.seq
		FROM collection_members m JOIN entries e ON e.id = m.entry_id
		WHERE m.collection_id = ? AND e.lifecycle <> ? AND m.seq > ?
		AND (e.workspace_id = ? OR EXISTS (SELECT 1 FROM grants g
			WHERE g.collection_id = m.collection_id AND g.source_workspace = e.workspace_id
			AND g.revoked_at IS NULL AND (g.target_workspace = '' OR g.target_workspace = ?)))
		ORDER BY m.seq LIMIT ?`,
		f.CollectionID, LifecyclePurged, f.AfterSeq, col.OwnerWorkspace, col.OwnerWorkspace, clampLimit(f.Limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CollectionMember
	for rows.Next() {
		var m CollectionMember
		if err := rows.Scan(&m.CollectionID, &m.EntryID, &m.AddedBy, &m.AddedAt, &m.Seq); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListEntryCollections returns the ids of the collections holding a live entry, paging
// with AfterID from the last collection of the previous call. A purged entry holds
// nothing, and a collection whose grant has been revoked no longer holds it: see
// ListCollectionMembers for both conditions, which this read repeats rather than
// re-derives.
func (r *reader) ListEntryCollections(ctx context.Context, entryID string, f CollectionFilter) ([]string, error) {
	rows, err := r.query(ctx, `SELECT m.collection_id FROM collection_members m
		JOIN entries e ON e.id = m.entry_id JOIN collections c ON c.id = m.collection_id
		WHERE m.entry_id = ? AND e.lifecycle <> ? AND m.collection_id > ?
		AND (e.workspace_id = c.owner_workspace OR EXISTS (SELECT 1 FROM grants g
			WHERE g.collection_id = m.collection_id AND g.source_workspace = e.workspace_id
			AND g.revoked_at IS NULL AND (g.target_workspace = '' OR g.target_workspace = c.owner_workspace)))
		ORDER BY m.collection_id LIMIT ?`, entryID, LifecyclePurged, f.AfterID, clampLimit(f.Limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Grant creates an active grant, or returns the identical active one.
func (t *txn) Grant(ctx context.Context, in GrantInput, actor Actor) (Grant, error) {
	if err := actor.validate(); err != nil {
		return Grant{}, err
	}
	if err := validID("workspace", in.SourceWorkspace); err != nil {
		return Grant{}, err
	}
	if in.TargetWorkspace == "" && in.CollectionID == "" {
		return Grant{}, fmt.Errorf("%w: a grant needs a target workspace or a collection", ErrInvalid)
	}
	if in.TargetWorkspace != "" {
		if err := validID("workspace", in.TargetWorkspace); err != nil {
			return Grant{}, err
		}
	}
	if in.CollectionID != "" {
		if _, err := t.GetCollection(ctx, in.CollectionID); err != nil {
			return Grant{}, err
		}
	}
	scope := in.Scope
	if scope == "" {
		scope = "workspace"
	}
	if !validScopes[scope] {
		return Grant{}, fmt.Errorf("%w: scope %q", ErrInvalid, scope)
	}
	if in.Permission != PermissionRead && in.Permission != PermissionReadWrite {
		return Grant{}, fmt.Errorf("%w: permission %q (ro or rw)", ErrInvalid, in.Permission)
	}
	existing, err := scanGrant(t.queryRow(ctx, "SELECT "+grantCols+` FROM grants WHERE source_workspace = ?
		AND target_workspace = ? AND coalesce(collection_id, '') = ? AND scope = ? AND revoked_at IS NULL`,
		in.SourceWorkspace, in.TargetWorkspace, in.CollectionID, scope))
	switch {
	case err == nil && existing.Permission == in.Permission:
		return existing, nil
	case err == nil:
		return Grant{}, fmt.Errorf("%w: an active %s grant %s exists; revoke it first", ErrConflict, existing.Permission, existing.ID)
	case !isNotFound(err):
		return Grant{}, err
	}
	id := newID("grant_")
	if _, err := t.exec(ctx, `INSERT INTO grants (id, source_workspace, target_workspace, collection_id, scope, permission,
		granted_by, granted_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, in.SourceWorkspace, in.TargetWorkspace,
		nullText(in.CollectionID), scope, in.Permission, strings.TrimSpace(actor.Principal), t.nowText()); err != nil {
		return Grant{}, err
	}
	if err := t.appendEvent(ctx, actor, eventRow{
		WorkspaceID: in.SourceWorkspace, Type: EventGrant, Data: map[string]any{
			"grant_id": id, "target_workspace": in.TargetWorkspace, "collection_id": in.CollectionID,
			"scope": scope, "permission": in.Permission,
		},
	}); err != nil {
		return Grant{}, err
	}
	return scanGrant(t.queryRow(ctx, "SELECT "+grantCols+" FROM grants WHERE id = ?", id))
}

// Revoke ends an active grant; the row stays as history.
func (t *txn) Revoke(ctx context.Context, grantID string, actor Actor) (Grant, error) {
	if err := actor.validate(); err != nil {
		return Grant{}, err
	}
	g, err := scanGrant(t.queryRow(ctx, "SELECT "+grantCols+" FROM grants WHERE id = ?", grantID))
	if err != nil {
		return Grant{}, fmt.Errorf("grant %s: %w", grantID, err)
	}
	if g.RevokedAt != "" {
		return g, nil
	}
	if _, err := t.exec(ctx, "UPDATE grants SET revoked_by = ?, revoked_at = ? WHERE id = ?",
		strings.TrimSpace(actor.Principal), t.nowText(), grantID); err != nil {
		return Grant{}, err
	}
	if err := t.appendEvent(ctx, actor, eventRow{
		WorkspaceID: g.SourceWorkspace, Type: EventRevoke, Data: map[string]any{"grant_id": grantID},
	}); err != nil {
		return Grant{}, err
	}
	return scanGrant(t.queryRow(ctx, "SELECT "+grantCols+" FROM grants WHERE id = ?", grantID))
}

// SetApplicability records an entry's standing in a target workspace, bound to the
// entry's served revision.
func (t *txn) SetApplicability(ctx context.Context, entryID, targetWorkspace, state string, actor Actor) (Applicability, error) {
	if err := actor.validate(); err != nil {
		return Applicability{}, err
	}
	if !validApplicability[state] {
		return Applicability{}, fmt.Errorf("%w: applicability %q", ErrInvalid, state)
	}
	if err := validID("workspace", targetWorkspace); err != nil {
		return Applicability{}, err
	}
	e, err := t.liveEntry(ctx, entryID)
	if err != nil {
		return Applicability{}, err
	}
	now := t.nowText()
	principal := strings.TrimSpace(actor.Principal)
	if _, err := t.exec(ctx, `INSERT INTO applicability (entry_id, target_workspace, state, revision, checked_by, checked_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (entry_id, target_workspace) DO UPDATE SET state = excluded.state,
		revision = excluded.revision, checked_by = excluded.checked_by, checked_at = excluded.checked_at`,
		entryID, targetWorkspace, state, e.Revision, principal, now); err != nil {
		return Applicability{}, err
	}
	if err := t.appendEvent(ctx, actor, eventRow{
		WorkspaceID: e.WorkspaceID, EntryID: entryID, Type: EventApplicability, Revision: e.Revision,
		Data: map[string]any{"target_workspace": targetWorkspace, "state": state},
	}); err != nil {
		return Applicability{}, err
	}
	return Applicability{EntryID: entryID, TargetWorkspace: targetWorkspace, State: state, Revision: e.Revision,
		CheckedBy: principal, CheckedAt: now}, nil
}
