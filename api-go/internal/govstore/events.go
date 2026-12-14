package govstore

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

// Event types in the append-only history (PAR-PROV-01 plus the lifecycle and sharing
// transitions). Adding a type needs code here, never a migration.
const (
	EventPropose           = "propose"
	EventImport            = "import"
	EventVote              = "vote"
	EventReject            = "reject"
	EventEdit              = "edit"
	EventRevisionAccepted  = "revision_accepted"
	EventRevisionRejected  = "revision_rejected"
	EventRevisionWithdrawn = "revision_withdrawn"
	EventPromote           = "promote"
	EventDemote            = "demote"
	EventStatus            = "status"
	EventSupersede         = "supersede"
	EventMerge             = "merge"
	EventRetract           = "retract"
	EventArchive           = "archive"
	EventRestore           = "restore"
	EventPurge             = "purge"
	EventExpiry            = "expiry"
	EventTierChange        = "tier_change"
	EventClassify          = "classify"
	EventAnchors           = "anchors"
	EventBaseline          = "baseline"
	EventStaleObserved     = "stale_observed"
	EventDriftCleared      = "drift_cleared"
	EventClaim             = "claim"
	EventRelation          = "relation"
	EventFeedback          = "feedback"
	EventCollection        = "collection"
	EventCollectionMember  = "collection_member"
	EventGrant             = "grant"
	EventRevoke            = "revoke"
	EventApplicability     = "applicability"
	EventNote              = "note"
	// EventGate records a change of an entry's required verification count.
	EventGate = "gate"
	// EventIndexBaseline records a workspace's change-tracking index baseline being
	// built or replaced (PAR-FRESH-06): automatically or by an explicit rebaseline, the
	// reason, and the HEAD it was taken at. It names no entry.
	EventIndexBaseline = "index_baseline"
	// EventMergeApproval records a human approver's attestation that they reviewed one
	// change (WS-57, PAR-REV-14): the repository, the head and merge base, and the digest
	// of the diff between them. EventMergeApprovalRevoked withdraws one by its seq. They
	// name no entry, and they enforce nothing: branch protection does.
	EventMergeApproval        = "merge_approval"
	EventMergeApprovalRevoked = "merge_approval_revoked"
	// Review subjects (WS-66, PAR-REV-06; review.go): a review record and each finding
	// it holds are created once, a finding's triage verdicts and re-anchorings follow.
	// These events name a review subject, never an entry (subject_kind).
	EventReviewRecord   = "review_record"
	EventReviewFinding  = "review_finding"
	EventReviewTriage   = "review_triage"
	EventReviewReanchor = "review_reanchor"
	// EventMemoryPolicy records a change of a workspace's memory write policy (WS-31,
	// PAR-GOV-07): the digests of the old and new policy and the admin human approver
	// who set it. It names no entry.
	EventMemoryPolicy = "memory_policy"
	// EventCorroborate records a principal restating a served memory instead of adding
	// a duplicate (WS-27): its first restatement, or one citing new evidence.
	EventCorroborate = "corroborate"
	// EventAnchorReanchor records a memory's quoted-code anchor following its code to
	// the lines it moved to (WS-28B): the range it left and the range it took.
	EventAnchorReanchor = "anchor_reanchor"
	// EventRePropose records a refused promotion (WS-N21): the evidence an approval
	// rested on changed before the entry could be promoted, so the transition was
	// refused with the re_propose outcome and the approvals that need re-casting.
	EventRePropose = "re_propose"
)

var validEventTypes = set(EventPropose, EventImport, EventVote, EventReject, EventEdit, EventRevisionAccepted,
	EventRevisionRejected, EventRevisionWithdrawn, EventPromote, EventDemote, EventStatus, EventSupersede,
	EventMerge, EventRetract, EventArchive, EventRestore, EventPurge, EventExpiry, EventTierChange, EventClassify,
	EventAnchors, EventBaseline, EventStaleObserved, EventDriftCleared, EventClaim, EventRelation, EventFeedback,
	EventCollection, EventCollectionMember, EventGrant, EventRevoke, EventApplicability, EventNote, EventGate, EventIndexBaseline,
	EventMergeApproval, EventMergeApprovalRevoked, EventReviewRecord, EventReviewFinding, EventReviewTriage,
	EventReviewReanchor, EventMemoryPolicy, EventCorroborate, EventAnchorReanchor, EventRePropose)

// eventSubjects is the subject kind each review event type names. Every other type
// names a memory (or nothing), so AppendEvent, which writes memory events, can never
// forge a review subject's history.
var eventSubjects = map[string]string{
	EventReviewRecord: SubjectReviewRecord, EventReviewFinding: SubjectReviewFinding,
	EventReviewTriage: SubjectReviewFinding, EventReviewReanchor: SubjectReviewFinding,
}

// Event is one immutable history record.
type Event struct {
	Seq         int64           `json:"seq"`
	WorkspaceID string          `json:"workspace_id"`
	EntryID     string          `json:"entry_id,omitempty"`
	Type        string          `json:"type"`
	Principal   string          `json:"principal"`
	SessionID   string          `json:"session_id,omitempty"`
	AgentID     string          `json:"agent_id,omitempty"`
	HeadSHA     string          `json:"head_sha,omitempty"`
	Revision    int64           `json:"revision,omitempty"`
	OldDigest   string          `json:"old_digest,omitempty"`
	NewDigest   string          `json:"new_digest,omitempty"`
	Note        string          `json:"note,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"`
	Redacted    bool            `json:"redacted,omitempty"`
	At          string          `json:"at"`
}

// EventFilter pages through the history by sequence number (a cursor feed).
type EventFilter struct {
	WorkspaceID string
	EntryID     string
	Types       []string
	// Revision, when set, keeps only the events of that revision.
	Revision int64
	AfterSeq int64
	Limit    int
}

// EventInput is a caller-authored event, for transitions the typed writers do not
// cover yet.
type EventInput struct {
	WorkspaceID string
	EntryID     string
	Type        string
	Revision    int64
	Note        string
	Data        any
}

// EventReader reads the history.
type EventReader interface {
	ListEvents(ctx context.Context, f EventFilter) ([]Event, error)
	// MemoryRevision is the workspace's memory revision: the seq of its newest event,
	// 0 when it has none. Every write appends an event, so it grows with every change
	// of the workspace's memory (WS-31, PAR-HAR-03).
	MemoryRevision(ctx context.Context, workspaceID string) (int64, error)
}

// EventWriter appends to the history. There is no update or delete.
type EventWriter interface {
	AppendEvent(ctx context.Context, in EventInput, actor Actor) (Event, error)
}

type eventRow struct {
	WorkspaceID string
	EntryID     string
	// SubjectKind is what EntryID names: a memory ("" means memory) or a review subject.
	// It must be the kind the event type names (eventSubjects).
	SubjectKind string
	Type        string
	Revision    int64
	OldDigest   string
	NewDigest   string
	Note        string
	Data        any
}

func (t *txn) appendEvent(ctx context.Context, actor Actor, ev eventRow) error {
	_, err := t.insertEvent(ctx, actor, ev)
	return err
}

func (t *txn) insertEvent(ctx context.Context, actor Actor, ev eventRow) (int64, error) {
	if !validEventTypes[ev.Type] {
		return 0, fmt.Errorf("%w: event type %q", ErrInvalid, ev.Type)
	}
	subject := cmp.Or(ev.SubjectKind, SubjectMemory)
	if want := cmp.Or(eventSubjects[ev.Type], SubjectMemory); subject != want {
		return 0, fmt.Errorf("%w: a %s event names a %s, not a %s", ErrInvalid, ev.Type, want, subject)
	}
	var data any
	// Only an explicitly presented Actor.Fence puts the generation on the event. A write
	// that merely runs under the transaction's lease (WithWriteFence) records nothing
	// here: events are served on the wire (entry provenance, history), so adding a field
	// to them on the default path would change the client-visible shape. The lease
	// decisions a caller needs are in write_fence_audit (WS-N6).
	p := actor.provenance()
	if p != nil {
		ev.Data = withProvenance(ev.Data, p)
	}
	if ev.Data != nil {
		s, err := encodeJSON(ev.Data)
		if err != nil {
			return 0, err
		}
		data = s
	}
	note := ev.Note
	if note == "" {
		note = actor.Note
	}
	var revision any
	if ev.Revision > 0 {
		revision = ev.Revision
	}
	res, err := t.exec(ctx, `INSERT INTO events (workspace_id, entry_id, type, principal, session_id, agent_id, head_sha,
		revision, old_digest, new_digest, note, data, at, subject_kind) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.WorkspaceID, nullText(ev.EntryID), ev.Type, strings.TrimSpace(actor.Principal), actor.SessionID,
		actor.AgentID, actor.HeadSHA, revision, ev.OldDigest, ev.NewDigest, nullText(note), data, t.nowText(), subject)
	if err != nil {
		return 0, fmt.Errorf("append %s event: %w", ev.Type, err)
	}
	return res.LastInsertId()
}

// withProvenance adds the write's provenance to an event's data. Data of another shape
// than a JSON object is nested under "data" so the provenance is never dropped.
func withProvenance(data any, p map[string]any) map[string]any {
	switch d := data.(type) {
	case nil:
		return map[string]any{"provenance": p}
	case map[string]any:
		out := make(map[string]any, len(d)+1)
		maps.Copy(out, d)
		out["provenance"] = p
		return out
	}
	return map[string]any{"data": data, "provenance": p}
}

// AppendEvent appends a caller-authored event. An entry event must name an existing
// entry that is not purged, and its workspace comes from that entry.
func (t *txn) AppendEvent(ctx context.Context, in EventInput, actor Actor) (Event, error) {
	if err := actor.validate(); err != nil {
		return Event{}, err
	}
	if err := t.assertActorFence(ctx, actor); err != nil {
		return Event{}, err
	}
	ws := in.WorkspaceID
	if in.EntryID != "" {
		e, err := t.liveEntry(ctx, in.EntryID)
		if err != nil {
			return Event{}, err
		}
		if ws != "" && ws != e.WorkspaceID {
			return Event{}, fmt.Errorf("%w: entry %s is not in workspace %s", ErrInvalid, in.EntryID, ws)
		}
		ws = e.WorkspaceID
	}
	if err := validID("workspace", ws); err != nil {
		return Event{}, err
	}
	seq, err := t.insertEvent(ctx, actor, eventRow{
		WorkspaceID: ws, EntryID: in.EntryID, Type: in.Type, Revision: in.Revision, Note: in.Note, Data: in.Data,
	})
	if err != nil {
		return Event{}, err
	}
	evs, err := t.ListEvents(ctx, EventFilter{WorkspaceID: ws, AfterSeq: seq - 1, Limit: 1})
	if err != nil {
		return Event{}, err
	}
	if len(evs) == 0 {
		return Event{}, ErrNotFound
	}
	return evs[0], nil
}

// ListEvents returns events in sequence order after f.AfterSeq. It needs a workspace
// or an entry, so no call reads the whole log.
func (r *reader) ListEvents(ctx context.Context, f EventFilter) ([]Event, error) {
	var where []string
	var args []any
	switch {
	case f.EntryID != "":
		where = append(where, "entry_id = ?")
		args = append(args, f.EntryID)
		if f.WorkspaceID != "" {
			where = append(where, "workspace_id = ?")
			args = append(args, f.WorkspaceID)
		}
	case f.WorkspaceID != "":
		where = append(where, "workspace_id = ?")
		args = append(args, f.WorkspaceID)
	default:
		return nil, fmt.Errorf("%w: ListEvents needs a workspace or an entry", ErrInvalid)
	}
	where = append(where, "seq > ?")
	args = append(args, f.AfterSeq)
	if f.Revision > 0 {
		where = append(where, "revision = ?")
		args = append(args, f.Revision)
	}
	if len(f.Types) > 0 {
		where = append(where, "type IN ("+placeholders(len(f.Types))+")")
		for _, ty := range f.Types {
			args = append(args, ty)
		}
	}
	args = append(args, clampLimit(f.Limit))
	rows, err := r.query(ctx, `SELECT seq, workspace_id, coalesce(entry_id, ''), type, principal, session_id, agent_id,
		head_sha, coalesce(revision, 0), old_digest, new_digest, coalesce(note, ''), coalesce(data, ''), redacted, at
		FROM events WHERE `+strings.Join(where, " AND ")+` ORDER BY seq LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var ev Event
		var data string
		var redacted int
		if err := rows.Scan(&ev.Seq, &ev.WorkspaceID, &ev.EntryID, &ev.Type, &ev.Principal, &ev.SessionID, &ev.AgentID,
			&ev.HeadSHA, &ev.Revision, &ev.OldDigest, &ev.NewDigest, &ev.Note, &data, &redacted, &ev.At); err != nil {
			return nil, err
		}
		if data != "" {
			ev.Data = json.RawMessage(data)
		}
		ev.Redacted = redacted == 1
		out = append(out, ev)
	}
	return out, rows.Err()
}

// MemoryRevision reads the seq of the workspace's newest event from the
// (workspace_id, seq) index.
func (r *reader) MemoryRevision(ctx context.Context, workspaceID string) (int64, error) {
	if err := validID("workspace", workspaceID); err != nil {
		return 0, err
	}
	var rev int64
	if err := r.queryRow(ctx, "SELECT coalesce(max(seq), 0) FROM events WHERE workspace_id = ?", workspaceID).Scan(&rev); err != nil {
		return 0, fmt.Errorf("memory revision of %s: %w", workspaceID, err)
	}
	return rev, nil
}
