package workspaceops

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// The mutation-outcome union is closed: every arm has a class, the classes cover it
// exactly, and the success predicate is true for the three success arms and false for
// every other arm, for an absent outcome and for an arm this build does not know
// (WS-N23 acceptance: an unknown future arm can never be read as success).
func TestMutationOutcomeUnionIsExhaustive(t *testing.T) {
	// The union is exactly the plan's eight arms. A new arm must be added here, in the
	// constants and in the class map in the same change.
	want := []string{"created", "corroborated", "updated", "already_exists", "conflict", "stale_revision", "locked", "refused"}
	if fmt.Sprint(MutationOutcomes) != fmt.Sprint(want) {
		t.Fatalf("MutationOutcomes = %v, want the plan's closed union %v", MutationOutcomes, want)
	}
	wantClass := map[string]string{
		OutcomeCreated: "success", OutcomeCorroborated: "success", OutcomeUpdated: "success",
		OutcomeAlreadyExists: "unchanged",
		OutcomeConflict:      "failure", OutcomeStaleRevision: "failure", OutcomeLocked: "failure", OutcomeRefused: "failure",
	}
	if len(wantClass) != len(MutationOutcomes) {
		t.Fatalf("the test's class map has %d arms, the union %d: an arm has no class", len(wantClass), len(MutationOutcomes))
	}
	wantSuccess := map[string]bool{OutcomeCreated: true, OutcomeCorroborated: true, OutcomeUpdated: true}
	for _, arm := range MutationOutcomes {
		class, ok := MutationOutcomeClass(arm)
		if !ok {
			t.Errorf("arm %q has no class: the union is not exhaustively classified", arm)
		}
		if class != wantClass[arm] {
			t.Errorf("arm %q classed %q, want %q", arm, class, wantClass[arm])
		}
		if got, want := MutationOutcomeSucceeded(arm), wantSuccess[arm]; got != want {
			t.Errorf("MutationOutcomeSucceeded(%q) = %v, want %v", arm, got, want)
		}
	}
	// The classification map and the union agree the other way too: no class exists for
	// an arm the union does not name.
	for arm := range mutationOutcomeClasses {
		if !slices.Contains(MutationOutcomes, arm) {
			t.Errorf("class map names %q, which is not in MutationOutcomes", arm)
		}
	}
}

// Every value outside the union — the empty string a result with no outcome carries, and
// a future arm — is neither success nor a known outcome, so no client code path can read
// it as one.
func TestUnknownMutationOutcomeIsNeverSuccess(t *testing.T) {
	for _, raw := range []string{"", "unknown", "succeeded", "ok", "created_v3", "Created", "CREATED"} {
		if _, ok := MutationOutcomeClass(raw); ok {
			t.Errorf("%q was classified: only the union's exact arms are known", raw)
		}
		if MutationOutcomeSucceeded(raw) {
			t.Errorf("MutationOutcomeSucceeded(%q) = true: an unknown arm must never be success", raw)
		}
	}
}

// Each refusal arm maps to the status the plan names: a stale revision and a conflict
// are 409 and the stale one carries the current revision and digest to rebase on; a busy
// store is 423 (locked) rather than the untyped 500 it used to be; a refused write is
// its own class's status. Every arm also names its refusal out loud, so a client can
// branch on the union rather than on error text.
func TestMutationRefusalsCarryTheirArm(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		outcome string
		code    string
		class   ErrorClass
		digest  bool // the stale arm carries a current digest
	}{
		{
			name: "stale revision",
			err: &govstore.ConflictError{EntryID: "ctx_1", BaseRevision: 1, CurrentRevision: 2, HeadRevision: 2,
				CurrentDigest: "deadbeef", Reason: "base revision is not the head"},
			outcome: OutcomeStaleRevision, code: OutcomeStaleRevision, class: ClassConflict, digest: true,
		},
		{
			// wrapped, as the store leaves it in an error chain
			name:    "stale revision, wrapped",
			err:     fmt.Errorf("edit ctx_1: %w", &govstore.ConflictError{EntryID: "ctx_1", BaseRevision: 1, CurrentRevision: 2, CurrentDigest: "cafe"}),
			outcome: OutcomeStaleRevision, code: OutcomeStaleRevision, class: ClassConflict, digest: true,
		},
		{
			name: "busy store is locked",
			err:  mapStoreErr(fmt.Errorf("%w: database is locked", govstore.ErrBusy)),
			// mapStoreErr already classes it; the refusal must still name the lock arm
			outcome: OutcomeLocked, code: OutcomeLocked, class: ClassLocked,
		},
		{
			name:    "a held lease is a conflict, not a lock",
			err:     mapStoreErr(fmt.Errorf("%w: holder on another host", govstore.ErrFenceHeld)),
			outcome: OutcomeConflict, code: OutcomeConflict, class: ClassConflict,
		},
		{
			name:    "quota conflict",
			err:     Conflict("workspace holds its envelope"),
			outcome: OutcomeConflict, code: OutcomeConflict, class: ClassConflict,
		},
		{
			name:    "invalid input",
			err:     fmt.Errorf("content is required: %w", ErrInvalidInput),
			outcome: OutcomeRefused, code: "invalid_input", class: ClassInvalidInput,
		},
		{
			name:    "missing entry",
			err:     fmt.Errorf("%w: no entry", os.ErrNotExist),
			outcome: OutcomeRefused, code: "not_found", class: ClassNotFound,
		},
		{
			name:    "missing authority",
			err:     ErrNotEntryAuthor,
			outcome: OutcomeRefused, code: "forbidden", class: ClassForbidden,
		},
		{
			name:    "unavailable dependency",
			err:     Unavailable("the core worker is not configured"),
			outcome: OutcomeRefused, code: "unavailable", class: ClassUnavailable,
		},
		{
			name:    "policy refuses as invalid input",
			err:     &MemoryPolicyError{Violations: []MemoryPolicyViolation{{Field: "content", Rule: "max_chars"}}},
			outcome: OutcomeRefused, code: "policy", class: ClassInvalidInput,
		},
		{
			name: "protected write is a forbidden policy refusal",
			err:  &MemoryPolicyError{Violations: []MemoryPolicyViolation{{Field: "tier", Rule: RuleProtectedField}}},
			// needs the human approver, so 403
			outcome: OutcomeRefused, code: "policy", class: ClassForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refusal, ok := MutationRefusalFor(tc.err)
			if !ok {
				t.Fatalf("%v did not classify as a typed refusal", tc.err)
			}
			if refusal.Outcome != tc.outcome || refusal.Code != tc.code || refusal.Class != tc.class {
				t.Fatalf("refusal = %+v, want outcome %q code %q class %v", refusal, tc.outcome, tc.code, tc.class)
			}
			if !slices.Contains(MutationOutcomes, refusal.Outcome) {
				t.Fatalf("refusal names %q, outside the closed union", refusal.Outcome)
			}
			if MutationOutcomeSucceeded(refusal.Outcome) {
				t.Fatalf("a refusal arm %q must never be read as success", refusal.Outcome)
			}
			if tc.digest && (refusal.CurrentDigest == "" || refusal.CurrentRevision == 0) {
				t.Fatalf("a stale-revision refusal must carry the current revision and digest: %+v", refusal)
			}
		})
	}
}

// A server fault is not a typed refusal: no outcome is claimed for it, so the transport
// keeps the plain error and its detail server-side (a refusal arm would tell a client the
// call can be retried or repaired when it cannot).
func TestInternalFaultClaimsNoOutcome(t *testing.T) {
	for _, err := range []error{
		nil,
		errors.New("boom"),
		&DomainError{Class: ClassInternal, Public: "internal error"},
	} {
		if refusal, ok := MutationRefusalFor(err); ok {
			t.Errorf("%v classified as %+v; a fault claims no outcome", err, refusal)
		}
	}
}

// markMutationOutcome fills updated for a write that returned a result without a more
// precise arm, and never overwrites one an op already set.
func TestMarkMutationOutcome(t *testing.T) {
	e := &ContextEntry{}
	markMutationOutcome(e)
	if e.OutcomeV2 != OutcomeUpdated {
		t.Fatalf("an unmarked result must report updated, got %q", e.OutcomeV2)
	}
	e2 := &ContextEntry{OutcomeV2: OutcomeAlreadyExists}
	markMutationOutcome(e2)
	if e2.OutcomeV2 != OutcomeAlreadyExists {
		t.Fatalf("markMutationOutcome overwrote a precise arm: %q", e2.OutcomeV2)
	}
	markMutationOutcome(nil) // nil-safe
}
