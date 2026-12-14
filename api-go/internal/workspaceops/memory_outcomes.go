package workspaceops

import (
	"errors"
	"os"

	"xmustard/api-go/internal/govstore"
)

// Typed write outcomes and the refusal vocabulary (WS-N23, PAR-GOV-13).
//
// Every governed-memory mutation returns exactly one outcome from a closed union, on
// the additive `outcome_v2` result member, and every refusal returns one of the union's
// failure arms in the error body beside the stable `code`. The union is closed so a
// client can branch on it, and read arithmetically: an arm this build does not know is
// never read as success (MutationOutcomeSucceeded), which is the point of naming the
// success arms rather than treating "not a failure" as success.
//
// This is additive. The legacy `outcome` member keeps its WS-27 meaning (created or
// corroborated on a propose, absent elsewhere) and no status code changes for a call
// that already had one: the one new status is 423 for a busy store, which used to be an
// untyped 500.
const (
	// OutcomeCreated: a proposal wrote a new entry.
	OutcomeCreated = "created"
	// OutcomeCorroborated: a proposal restated served memory and was recorded as a
	// corroboration of it instead of adding an entry.
	OutcomeCorroborated = "corroborated"
	// OutcomeUpdated: the mutation changed the entry (a revision, a tier, a lifecycle
	// state, an expiry, or a vote that settled it).
	OutcomeUpdated = "updated"
	// OutcomeAlreadyExists: the requested state was already the entry's state, so the
	// call wrote nothing. It succeeded, but nothing changed.
	OutcomeAlreadyExists = "already_exists"
	// OutcomeConflict: the request conflicts with the entry's current state (a lost
	// lease, a readonly verified entry, a quota or envelope). 409.
	OutcomeConflict = "conflict"
	// OutcomeStaleRevision: the edit or vote named a base revision that is not the
	// entry's head. 409, carrying the current revision and digest to rebase on.
	OutcomeStaleRevision = "stale_revision"
	// OutcomeLocked: another writer holds the store past its busy timeout. 423.
	OutcomeLocked = "locked"
	// OutcomeRefused: the mutation was refused before it ran (invalid input, missing
	// authority, a write-policy violation, an unknown target). 400, 403, 404 or 503
	// by the error's own class.
	OutcomeRefused = "refused"
)

// MutationOutcomes is the closed union, in the plan's order. A client may treat the
// list as exhaustive for this build; a value not in it is a future arm and is neither
// success nor unchanged.
var MutationOutcomes = []string{
	OutcomeCreated, OutcomeCorroborated, OutcomeUpdated, OutcomeAlreadyExists,
	OutcomeConflict, OutcomeStaleRevision, OutcomeLocked, OutcomeRefused,
}

// Outcome classes: what a client may conclude from an arm without knowing it. The
// class of an unknown arm is not classSucceeded, so an unknown future arm is never
// read as success.
const (
	classSucceeded = "success"
	classUnchanged = "unchanged"
	classFailed    = "failure"
)

// mutationOutcomeClasses is the exhaustive classification of the union. A new arm must
// be added here in the same change as its constant (TestMutationOutcomeUnionIsExhaustive
// walks MutationOutcomes and fails on an arm with no class).
var mutationOutcomeClasses = map[string]string{
	OutcomeCreated:       classSucceeded,
	OutcomeCorroborated:  classSucceeded,
	OutcomeUpdated:       classSucceeded,
	OutcomeAlreadyExists: classUnchanged,
	OutcomeConflict:      classFailed,
	OutcomeStaleRevision: classFailed,
	OutcomeLocked:        classFailed,
	OutcomeRefused:       classFailed,
}

// MutationOutcomeClass reports the class of a mutation outcome and whether the outcome
// is one this build knows. ok is false for any string outside the closed union.
func MutationOutcomeClass(outcome string) (class string, ok bool) {
	class, ok = mutationOutcomeClasses[outcome]
	return class, ok
}

// MutationOutcomeSucceeded reports whether a mutation outcome means the mutation took
// effect. A result is a success only when its arm is a known success arm: an unknown
// arm, an absent (empty) arm and the unchanged/failure arms are all false, so a client
// can never infer success from a value it does not understand.
func MutationOutcomeSucceeded(outcome string) bool {
	class, ok := mutationOutcomeClasses[outcome]
	return ok && class == classSucceeded
}

// MutationRefusal is the typed refusal a governed-memory mutation answers: its union
// arm, a stable machine-readable code, the error class that decides the HTTP status,
// and — for a stale revision — the head, base, current revision and current digest the
// caller rebases on. It is written beside the legacy `error` member, additively.
type MutationRefusal struct {
	Outcome string `json:"outcome"`
	// Code is stable and narrower than the arm: it says WHY, where the arm says what
	// kind of answer it is (policy, forbidden, not_found, invalid_input, unavailable,
	// conflict, locked, stale_revision).
	Code string `json:"code"`
	// Class is the domain-error class, which the HTTP layer maps to a status. It is not
	// serialized: the status is on the wire, the class is not a client vocabulary.
	Class ErrorClass `json:"-"`
	// Stale-revision details, set only for OutcomeStaleRevision.
	BaseRevision    int64  `json:"base_revision,omitempty"`
	CurrentRevision int64  `json:"current_revision,omitempty"`
	HeadRevision    int64  `json:"head_revision,omitempty"`
	CurrentDigest   string `json:"current_digest,omitempty"`
}

// codeForClass is the refusal code a domain-error class carries when the arm is refused.
func codeForClass(c ErrorClass) string {
	switch c {
	case ClassConflict:
		return OutcomeConflict
	case ClassLocked:
		return OutcomeLocked
	case ClassNotFound:
		return "not_found"
	case ClassForbidden:
		return "forbidden"
	case ClassUnavailable:
		return "unavailable"
	default:
		return "invalid_input"
	}
}

// MutationRefusalFor maps a governed-memory mutation error to its typed refusal. It
// reports false for an internal fault (or an error it cannot classify), whose detail
// the transport keeps server-side, so no outcome is claimed for it.
func MutationRefusalFor(err error) (*MutationRefusal, bool) {
	if err == nil {
		return nil, false
	}
	// A revision compare-and-set that lost is the stale-revision refusal, and it names
	// the current revision and digest to rebase on. It is checked before the lock class
	// and the generic conflict class because a *ConflictError also satisfies their
	// checks, so the digest-bearing arm wins either way.
	var ce *govstore.ConflictError
	if errors.As(err, &ce) {
		return &MutationRefusal{
			Outcome: OutcomeStaleRevision, Code: OutcomeStaleRevision, Class: ClassConflict,
			BaseRevision: ce.BaseRevision, CurrentRevision: ce.CurrentRevision,
			HeadRevision: ce.HeadRevision, CurrentDigest: ce.CurrentDigest,
		}, true
	}
	// A store held by another writer past its busy timeout is a lock: the same call can
	// succeed once it is free. mapStoreErr already classes it, and this arm covers an
	// error that reached here unwrapped. It is consulted here (not only by class) so a
	// lock that arrives inside another error's chain still names the locked arm; the
	// class arm below covers it either way. A live governance write lease is a state
	// conflict (it is refused so a stale writer cannot commit), which keeps its
	// documented 409.
	if errors.Is(err, govstore.ErrBusy) {
		return &MutationRefusal{Outcome: OutcomeLocked, Code: OutcomeLocked, Class: ClassLocked}, true
	}
	if errors.Is(err, govstore.ErrFenceHeld) {
		return &MutationRefusal{Outcome: OutcomeConflict, Code: OutcomeConflict, Class: ClassConflict}, true
	}
	// A write-policy refusal is checked before the domain-error classes: it unwraps to
	// ErrInvalidInput, but a protected-field refusal needs the human approver and is a
	// 403, and both keep the policy code.
	var policy *MemoryPolicyError
	if errors.As(err, &policy) {
		return policyRefusal(policy), true
	}
	if de, ok := AsDomainError(err); ok {
		if de.Class == ClassInternal {
			return nil, false // a fault is not a typed refusal; its detail stays server-side
		}
		return domainRefusal(de), true
	}
	// Authority refusals answer 403 and are audited by the transport. ErrReadonlyVerified
	// is wrapped in a Conflict at its source, so it reaches the conflict arm above and
	// never here; it is listed for the case an unwrapped one is returned.
	for _, denied := range []error{ErrNotEntryAuthor, ErrApproverRequired, ErrVerifierRequired, ErrSameOwner, ErrReadonlyVerified} {
		if errors.Is(err, denied) {
			return &MutationRefusal{Outcome: OutcomeRefused, Code: "forbidden", Class: ClassForbidden}, true
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return &MutationRefusal{Outcome: OutcomeRefused, Code: "not_found", Class: ClassNotFound}, true
	}
	if IsInvalidInput(err) {
		return &MutationRefusal{Outcome: OutcomeRefused, Code: "invalid_input", Class: ClassInvalidInput}, true
	}
	return nil, false
}

// policyRefusal is the typed refusal for a write-policy violation: a protected-field
// refusal needs the human approver and is a 403; any other violation is 400.
func policyRefusal(policy *MemoryPolicyError) *MutationRefusal {
	if policy.NeedsHumanApprover() {
		return &MutationRefusal{Outcome: OutcomeRefused, Code: "policy", Class: ClassForbidden}
	}
	return &MutationRefusal{Outcome: OutcomeRefused, Code: "policy", Class: ClassInvalidInput}
}

// domainRefusal is the typed refusal for a non-internal domain error: the class decides
// the arm (a conflict or a lock) and the status, and the arm is refused otherwise.
func domainRefusal(de *DomainError) *MutationRefusal {
	outcome := OutcomeRefused
	switch de.Class {
	case ClassConflict:
		outcome = OutcomeConflict
	case ClassLocked:
		outcome = OutcomeLocked
	}
	return &MutationRefusal{Outcome: outcome, Code: codeForClass(de.Class), Class: de.Class}
}

// markMutationOutcome fills a mutation result's typed outcome when the operation did
// not set a more precise one: a governed-memory write that ran and changed the entry
// reports updated rather than no outcome at all. An op that changed nothing sets its arm
// itself, before this runs: already_exists when the requested state was already held,
// including a verify that re-cast its own identical verdict or report and so moved no
// tally, state or revision (the audit event it recorded is not a change to the entry).
func markMutationOutcome(e *ContextEntry) {
	if e != nil && e.OutcomeV2 == "" {
		e.OutcomeV2 = OutcomeUpdated
	}
}
