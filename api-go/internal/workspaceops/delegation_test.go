package workspaceops

import (
	"errors"
	"slices"
	"testing"
)

// WS-N13 (OQ-N13 default): a delegated principal is a SEPARATE identity with its own
// role and capability scope, and approval is never inherited. These tests exercise the
// token record, its resolution cap, the mint-time claim, the verification guard and the
// human-approval refusal, and they pin the parent direct-call behavior as unchanged.

// mintParent mints (or re-mints) the parent principal a delegate leans on.
func mintParent(t *testing.T, dir, parent string) {
	t.Helper()
	if _, err := MintIdentityToken(dir, parent, RoleAdmin, 0, nil, TokenIdentity{Owner: parent, Kind: PrincipalAgent}); err != nil {
		t.Fatalf("mint parent %s: %v", parent, err)
	}
}

// delegatedToken mints a token for a fresh delegate under parent via the same call the
// admin API and the ops CLI use.
func delegatedToken(t *testing.T, dir, parent, id, role string, caps ...string) string {
	t.Helper()
	mintParent(t, dir, parent)
	raw, err := MintIdentityToken(dir, id, role, 0, nil, TokenIdentity{Owner: parent, Kind: PrincipalAgent,
		DelegatedBy: parent, Capabilities: caps})
	if err != nil {
		t.Fatalf("delegate %s under %s: %v", id, parent, err)
	}
	return raw
}

// TestDelegationIsASeparatePrincipal pins the identity the delegate resolves to: a
// distinct principal id, kind and owner recorded, its parent named, and no role beyond
// the capability scope its parent granted.
func TestDelegationIsASeparatePrincipal(t *testing.T) {
	dir := t.TempDir()
	raw := delegatedToken(t, dir, "parent", "child", "proposer+verifier", RoleVerifier, RoleProposer)
	p := ResolveToken(dir, raw)
	if p == nil {
		t.Fatal("delegated token did not resolve")
	}
	if p.ID != "child" || p.Owner != "parent" || p.DelegatedBy != "parent" {
		t.Fatalf("delegate identity: %+v", p)
	}
	if !p.Has(RoleVerifier) || !p.Has(RoleProposer) || p.Has(RoleAdmin) || p.Has(RoleHumanApprover) {
		t.Fatalf("delegate roles: %v", p.RoleSet())
	}
	// the listing names the delegation, never the secret
	for _, lp := range ListPrincipals(dir) {
		if lp.ID == "child" && (lp.DelegatedBy != "parent" ||
			!slices.Equal(lp.Capabilities, []string{RoleVerifier, RoleProposer, RoleReader})) {
			t.Fatalf("listing: %+v", lp)
		}
	}
}

// TestDelegationCannotWidenAtMint refuses a delegate whose roles exceed the capability
// scope, an unknown capability, and a delegation to a principal that does not exist (a
// delegation claim is explicit; nothing is inferred).
func TestDelegationCannotWidenAtMint(t *testing.T) {
	dir := t.TempDir()
	mintParent(t, dir, "parent")
	cases := map[string]TokenIdentity{
		"role wider than the grant": TokenIdentity{Owner: "parent", DelegatedBy: "parent", Capabilities: []string{RoleReader}},
		"unknown capability":        TokenIdentity{Owner: "parent", DelegatedBy: "parent", Capabilities: []string{"root"}},
		"unknown parent":            TokenIdentity{Owner: "parent", DelegatedBy: "ghost", Capabilities: []string{RoleProposer}},
		"capabilities, no parent":   TokenIdentity{Owner: "parent", Capabilities: []string{RoleProposer}},
		"delegates to itself":       TokenIdentity{Owner: "x", DelegatedBy: "kid", Capabilities: []string{RoleProposer}},
	}
	for name, ident := range cases {
		if _, err := MintIdentityToken(dir, "kid", "proposer", 0, nil, ident); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: a broken delegation was minted: %v", name, err)
		}
	}
	// the same identity under a matching grant is allowed
	if _, err := MintIdentityToken(dir, "kid", "proposer", 0, nil,
		TokenIdentity{Owner: "parent", DelegatedBy: "parent", Capabilities: []string{RoleProposer}}); err != nil {
		t.Fatalf("a fitting delegation was refused: %v", err)
	}
}

// TestDelegationRecordWiderThanGrantIsCappedAndMarked simulates a hand-edited token
// store: the record's role is admin while the parent granted only proposer. Resolution
// caps the roles and marks the record, so the middleware refuses the token rather than
// serving it with widened access.
func TestDelegationRecordWiderThanGrantIsCappedAndMarked(t *testing.T) {
	dir := t.TempDir()
	raw := delegatedToken(t, dir, "parent", "child", "proposer", RoleProposer)
	recs, err := loadTokenRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	edited := false
	for i := range recs {
		if recs[i].ID == "child" {
			recs[i].Role = RoleAdmin
			edited = true
		}
	}
	if !edited {
		t.Fatal("delegate record not found")
	}
	if err := writeJSON(tokensPath(dir), recs); err != nil {
		t.Fatal(err)
	}
	invalidateTokenCache(dir)
	p := ResolveToken(dir, raw)
	if p == nil {
		t.Fatal("the capped record did not resolve")
	}
	if !p.DelegationExceeded {
		t.Fatalf("a record wider than its grant must be marked: %+v", p)
	}
	if p.Has(RoleAdmin) || p.Has(RoleVerifier) || !p.Has(RoleProposer) {
		t.Fatalf("the capped roles are wrong: %+v", p.RoleSet())
	}
}

// TestDelegatedAgentCannotSelfVerifyThroughParent exercises the acceptance points: a
// delegated proposal cannot be approved by the delegate itself, nor by its parent (no
// inherited approval), nor by a sibling delegate of the same parent; an INDEPENDENT
// verifier succeeds; and each refused verdict is audited.
func TestDelegatedAgentCannotSelfVerifyThroughParent(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	mintParent(t, dir, "parent")
	for _, id := range []string{"child-1", "child-2"} {
		if _, err := MintIdentityToken(dir, id, "agent", 0, nil, TokenIdentity{Owner: "parent",
			DelegatedBy: "parent", Capabilities: []string{RoleProposer, RoleVerifier}}); err != nil {
			t.Fatal(err)
		}
	}

	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{Title: "t",
		Content: "the build uses make"}}, ContextActor{ID: "child-1", Owner: "parent", DelegatedBy: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	refusals := []struct {
		name  string
		voter ContextActor
	}{
		{"the delegate itself", ContextActor{ID: "child-1", Owner: "parent", DelegatedBy: "parent"}},
		{"the delegating parent", ContextActor{ID: "parent", Owner: "parent"}},
		{"a sibling delegate", ContextActor{ID: "child-2", Owner: "parent", DelegatedBy: "parent"}},
	}
	for _, r := range refusals {
		if _, err := VerifyContextOutcome(dir, ws, e.ID, r.voter, VerifyRequest{}); !errors.Is(err, ErrDelegatedSelfVerify) {
			t.Fatalf("%s verified the delegated proposal: %v", r.name, err)
		}
	}
	// refusals were audited, once per refused verdict, with the entry as target
	audited := 0
	events, err := loadAuditEvents(dir, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Action == AuditDelegationRefused && ev.TargetID == e.ID {
			audited++
		}
	}
	if audited != len(refusals) {
		t.Fatalf("refusals audited %d times, want %d: %+v", audited, len(refusals), events)
	}

	// an independent verifier with no delegation connection completes the gate
	got, err := VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "peer-1"}, VerifyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Promoted {
		t.Fatalf("one independent peer promoted a two-peer gate: %+v", got)
	}
	got, err = VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "peer-2"}, VerifyRequest{})
	if err != nil || !got.Promoted || got.VerificationMode != VerificationPeer {
		t.Fatalf("independent verifiers did not promote: %v %+v", err, got)
	}
}

// TestDirectParentApprovalRulesAreUnchanged pins the compatibility default: an entry
// written by an ordinary (undelegated) author verifies exactly as before — a vote it
// casts on its own memory is recorded but does not count (author exclusion), and two
// ordinary peers promote it.
func TestDirectParentApprovalRulesAreUnchanged(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{Title: "t",
		Content: "the build uses make"}}, ContextActor{ID: "alice", Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	// the author's own vote is admitted as before, and does not promote on its own
	got, err := VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "alice", Owner: "alice"}, VerifyRequest{})
	if err != nil {
		t.Fatalf("an ordinary author's own vote was refused: %v", err)
	}
	if got.Promoted {
		t.Fatalf("an author's own vote promoted its memory: %+v", got)
	}
	if _, err := VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "bob", Owner: "bob"}, VerifyRequest{}); err != nil {
		t.Fatal(err)
	}
	got, err = VerifyContextOutcome(dir, ws, e.ID, ContextActor{ID: "carol", Owner: "carol"}, VerifyRequest{})
	if err != nil || !got.Promoted || got.VerificationMode != VerificationPeer {
		t.Fatalf("ordinary peers did not promote: %v %+v", err, got)
	}
}

// TestDelegatedHumanTokenIsNotAnApprover: an approval needs the human's own token, so a
// delegate of a human approver's token resolves as a delegate but cannot sign.
func TestDelegatedHumanTokenIsNotAnApprover(t *testing.T) {
	dir, ws := t.TempDir(), "ws"
	if _, err := MintIdentityToken(dir, "alice", RoleHumanApprover, 0, nil,
		TokenIdentity{Owner: "alice", Kind: PrincipalHuman}); err != nil {
		t.Fatal(err)
	}
	raw, err := MintIdentityToken(dir, "alice-agent", RoleHumanApprover, 0, nil, TokenIdentity{Owner: "alice",
		Kind: PrincipalHuman, DelegatedBy: "alice", Capabilities: []string{RoleHumanApprover}})
	if err != nil {
		t.Fatalf("a delegate of an approver's token could not be minted: %v", err)
	}
	p := ResolveToken(dir, raw)
	if p == nil || p.DelegatedBy != "alice" {
		t.Fatalf("the delegate did not resolve: %+v", p)
	}
	if _, err := AuthorizeHumanApprover(dir, ws, raw, TokenTyped); !errors.Is(err, ErrHumanApproverRequired) {
		t.Fatalf("a delegate signed as an approver: %v", err)
	}
}

// TestDelegationSurvivesRotation keeps the delegation on the rotated secret, so a
// rotation neither widens the delegate's roles nor silently detaches it from its parent.
func TestDelegationSurvivesRotation(t *testing.T) {
	dir := t.TempDir()
	mintParent(t, dir, "parent")
	if _, err := MintIdentityToken(dir, "child", "proposer", 0, nil, TokenIdentity{Owner: "parent",
		DelegatedBy: "parent", Capabilities: []string{RoleProposer}}); err != nil {
		t.Fatal(err)
	}
	raw, err := RotateToken(dir, "child", 0)
	if err != nil {
		t.Fatal(err)
	}
	p := ResolveToken(dir, raw)
	if p == nil || p.DelegatedBy != "parent" || p.Owner != "parent" || !p.Has(RoleProposer) || p.Has(RoleVerifier) {
		t.Fatalf("rotation changed the delegation: %+v", p)
	}
}

// TestDelegatedApproverQueueSkipsWhatTheGuardWouldRefuse: a direct caller can build a
// HumanApprover from a delegate's principal (AuthorizeHumanApprover refuses the token, but
// the struct is exported), so the queue must not offer it a vote the per-vote guard would
// refuse. An ordinary approver's queue is unchanged.
func TestDelegatedApproverQueueSkipsWhatTheGuardWouldRefuse(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	delegatedToken(t, dir, "parent", "child", "proposer+verifier", RoleProposer, RoleVerifier)
	if _, err := MintIdentityToken(dir, "parent", RoleHumanApprover, 0, nil,
		TokenIdentity{Owner: "parent", Kind: PrincipalHuman}); err != nil {
		t.Fatal(err)
	}
	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{Title: "t",
		Content: "the build uses make"}}, ContextActor{ID: "child", Owner: "parent", DelegatedBy: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	// the delegate of the parent is not offered its own write
	delegate := HumanApprover{Principal: Principal{ID: "child", Owner: "parent", Kind: PrincipalAgent,
		Role: "proposer+verifier", Roles: ExpandRoles("proposer+verifier"), DelegatedBy: "parent"},
		Assurance: AssuranceAdvisory}
	q, err := HumanApprovalQueue(dir, ws, delegate, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if q.Total != 0 {
		t.Fatalf("the delegate's queue offers a vote the guard would refuse: %+v", q.Items)
	}
	// an ordinary approver sees it and may vote
	h := humanApprover("alice", "alice")
	q, err = HumanApprovalQueue(dir, ws, h, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if q.Total != 1 || q.Items[0].EntryID != e.ID {
		t.Fatalf("an ordinary approver's queue dropped the proposal: %+v", q.Items)
	}
	if _, err := HumanVerdict(dir, ws, e.ID, h, OutcomeApprove, 0, ""); err != nil {
		t.Fatalf("an independent approver could not vote: %v", err)
	}
}
