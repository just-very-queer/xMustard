package workspaceops

import (
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// withIdempotent opts a proposal into same-principal idempotency (WS-N22).
func withIdempotent(r *RememberRequest) { r.Idempotent = true }

// A same-principal repeat of the same normalized content is one proposal with repeats=2,
// not a second entry (WS-N22, OQ-N22's opt-in default). Case and whitespace fold together
// through the dedupe exact key, and the second call returns the first proposal's id.
func TestIdempotentRepeatIsOneProposalWithRepeatsTwo(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	first := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"},
		"Integration tests use the fake gateway on port 9099.", withIdempotent)
	if first.Outcome != OutcomeCreated || first.Repeats != 1 {
		t.Fatalf("a first idempotent proposal is created with repeats 1: %+v", first)
	}
	repeat := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"},
		"  integration TESTS use the fake   gateway on port 9099. ", withIdempotent)
	if repeat.ID != first.ID || repeat.Outcome != OutcomeCreated || repeat.Repeats != 2 {
		t.Fatalf("a normalized-equal repeat folds onto the first proposal with repeats 2: %+v", repeat)
	}
	// Still exactly one active entry: the repeat wrote no second row.
	if n := activeCount(t, dir, ws); n != 1 {
		t.Fatalf("%d entries after a repeat, want 1", n)
	}
}

// A self-repeat never reaches quorum: the repeats counter is not a vote, so a proposal
// the same principal restated many times still needs its distinct peers to promote.
func TestIdempotentSelfRepeatNeverReachesQuorum(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	p := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"}, portFact, withIdempotent)
	for i := 0; i < 5; i++ {
		again := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"}, portFact, withIdempotent)
		if again.ID != p.ID || again.Promoted {
			t.Fatalf("repeat %d of %d promoted or split: %+v", i+2, again.Repeats, again)
		}
	}
	if got := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"}, portFact, withIdempotent); got.Repeats != 7 {
		t.Fatalf("a sixth repeat counts %d, want 7", got.Repeats)
	}
	ce, _ := entryView(t, dir, ws, p.ID, false)
	if ce.Promoted || ce.Status != govstore.StatusPending {
		t.Fatalf("repeats promoted a proposal without a peer: %+v", ce)
	}
	// Its own votes are zero: a repeat added none.
	if len(ce.Verifications) != 0 {
		t.Fatalf("a repeat cast a vote: %+v", ce.Verifications)
	}
	// The peer approvals still carry it over the line, and the self-repeats are not votes.
	if e, err := VerifyContext(dir, ws, p.ID, "peer-1", true, ""); err != nil || e.Promoted {
		t.Fatalf("one peer approval promoted: %+v %v", e, err)
	}
	if e, err := VerifyContext(dir, ws, p.ID, "peer-2", true, ""); err != nil || !e.Promoted {
		t.Fatalf("two peer approvals did not promote: %+v %v", e, err)
	}
}

// Two principals count two: each principal's own repeat folds onto its own proposal, so
// the same content proposed by two principals is two proposals (each still needing its
// own evidence and approval), not one.
func TestIdempotentRepeatIsPerPrincipal(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	a := rememberAs(t, dir, ws, ContextActor{ID: "agent-a"}, portFact, withIdempotent)
	b := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"}, portFact, withIdempotent)
	if a.ID == b.ID {
		t.Fatalf("two principals folded onto one proposal: %+v", a)
	}
	if a.Repeats != 1 || b.Repeats != 1 {
		t.Fatalf("each principal's proposal starts at repeats 1: a=%d b=%d", a.Repeats, b.Repeats)
	}
	// A repeat by each still folds onto that principal's own proposal.
	if again := rememberAs(t, dir, ws, ContextActor{ID: "agent-a"}, portFact, withIdempotent); again.ID != a.ID || again.Repeats != 2 {
		t.Fatalf("agent-a's repeat: %+v", again)
	}
	if again := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"}, portFact, withIdempotent); again.ID != b.ID || again.Repeats != 2 {
		t.Fatalf("agent-b's repeat: %+v", again)
	}
	if n := activeCount(t, dir, ws); n != 2 {
		t.Fatalf("%d proposals for two principals, want 2", n)
	}
}

// Without the opt-in the behaviour is exactly what it was: each call is a new proposal
// (the pending-duplicate case that must keep creating a second entry).
func TestRepeatWithoutOptInStillCreatesASecondProposal(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	first := rememberAs(t, dir, ws, ContextActor{ID: "agent-d"}, portFact)
	again := rememberAs(t, dir, ws, ContextActor{ID: "agent-d"}, portFact)
	if first.ID == again.ID {
		t.Fatalf("a non-idempotent repeat folded onto the first proposal (it must not): %+v", again)
	}
	if again.Repeats != 0 {
		t.Fatalf("a non-idempotent proposal reports repeats %d, want none", again.Repeats)
	}
	if n := activeCount(t, dir, ws); n != 2 {
		t.Fatalf("%d entries after a non-idempotent repeat, want 2", n)
	}
}

// A bare restatement that states intent (supersedes, claims or relations) is not folded
// onto the pending proposal: it means something more than a repeat.
func TestIdempotentRepeatDoesNotFoldOnIntent(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	base := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"},
		"Payments listens on 8081 (the sidecar has 8080).", withIdempotent)
	// A restatement naming supersedes is intentionally its own proposal even when
	// idempotent, because it is not a bare restatement.
	withSupersedes := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"},
		"Payments listens on 8081 (the sidecar has 8080).", withIdempotent, func(r *RememberRequest) {
			r.Supersedes = []string{base.ID}
		})
	if withSupersedes.ID == base.ID {
		t.Fatalf("an intent-carrying restatement folded onto the pending proposal: %+v", withSupersedes)
	}
}

// A repeat after the proposal promoted is a corroboration of served memory, not a fold:
// the exact restatement of served memory corroborates it (WS-27) before idempotency runs.
func TestIdempotentRepeatAfterPromotionCorroborates(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	served := promoted(t, dir, ws, "author", portFact)
	again := rememberAs(t, dir, ws, ContextActor{ID: "author"}, portFact, withIdempotent)
	if again.Outcome != OutcomeCorroborated || again.ID != served.ID || again.Corroborations != 1 {
		t.Fatalf("a repeat of served memory corroborates it rather than folding: %+v", again)
	}
	if again.Repeats != 0 {
		t.Fatalf("a corroboration reported repeats %d, want none", again.Repeats)
	}
}

// The repeat path's content is the stored proposal's, not the request's text, so a caller
// that repeats with different casing gets the proposal as it was stored.
func TestIdempotentRepeatReturnsStoredContent(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	first := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"},
		"Integration tests use the fake gateway on port 9099.", withIdempotent)
	repeat := rememberAs(t, dir, ws, ContextActor{ID: "agent-b"},
		"INTEGRATION tests use the fake gateway on port 9099.", withIdempotent)
	if repeat.ID != first.ID {
		t.Fatalf("repeat split from the proposal: %+v", repeat)
	}
	if !strings.Contains(repeat.Content, "Integration") {
		t.Fatalf("a repeat returns the stored content: %q", repeat.Content)
	}
}
