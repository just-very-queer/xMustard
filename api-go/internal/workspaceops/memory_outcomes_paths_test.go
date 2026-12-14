package workspaceops

import (
	"testing"
)

// Every governed-memory write result carries exactly one arm of the closed union, and
// the arm says what actually happened (WS-N23). This drives the real API of each write
// path — a proposal that creates, a restatement that corroborates, an edit, an edit that
// changes nothing, a tier change, a retire and a restore — and checks the arm and the
// success class of each. The refusal arms (stale_revision, locked, conflict, refused) are
// covered from the error side by TestMutationRefusalsCarryTheirArm.
func TestWritePathsStampTheirMutationOutcome(t *testing.T) {
	dir, ws := multiAgentDir(t), "ws"
	check := func(name, got, want string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: outcome_v2 = %q, want %q", name, got, want)
		}
		// Assert the success class of each arm explicitly, so an arm that should read as
		// success cannot slip through as unchanged or failure.
		wantSucceeded := want == OutcomeCreated || want == OutcomeCorroborated || want == OutcomeUpdated
		if got := MutationOutcomeSucceeded(want); got != wantSucceeded {
			t.Fatalf("%s: MutationOutcomeSucceeded(%q) = %v, want %v", name, want, got, wantSucceeded)
		}
	}

	proposal := rememberAs(t, dir, ws, ContextActor{ID: "author"}, "first fact about the build")
	check("propose", proposal.OutcomeV2, "created")
	// promoted() re-verifies and returns the entry as the vote left it, so take the
	// entry's id from the proposal and confirm the vote itself reports updated.
	e := proposal
	for _, peer := range []string{"peer-1", "peer-2"} {
		voted, err := VerifyContext(dir, ws, e.ID, peer, true, "")
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		check("verify vote on "+peer, voted.OutcomeV2, "updated")
		e = voted
	}
	if !e.Promoted {
		t.Fatalf("not promoted: %+v", e)
	}

	restated := rememberAs(t, dir, ws, ContextActor{ID: "peer-1"}, "first fact about the build")
	check("restatement corroborates", restated.OutcomeV2, "corroborated")
	if restated.ID != e.ID {
		t.Fatalf("a corroboration returns the served entry: %s vs %s", restated.ID, e.ID)
	}

	// An in-place edit that stores nothing (identical content) is already_exists; one
	// that changes the text is updated.
	const current = "first fact about the build"
	noChange, err := UpdateContextContent(dir, ws, e.ID, current, ContextActor{ID: "author", Admin: true})
	if err != nil {
		t.Fatalf("no-op legacy edit: %v", err)
	}
	check("no-op legacy edit", noChange.OutcomeV2, "already_exists")
	updated, err := UpdateContextContent(dir, ws, e.ID, current+", corrected", ContextActor{ID: "author", Admin: true})
	if err != nil {
		t.Fatalf("legacy edit: %v", err)
	}
	check("legacy edit", updated.OutcomeV2, "updated")

	// A focused edit is a pending revision; it changed the entry, so updated.
	edit, err := EditContext(dir, ws, e.ID, EditRequest{BaseRevision: headRevision(t, dir, ws, e.ID), Reason: "tighten",
		OldString: "corrected", NewString: "verified"}, ContextActor{ID: "author"})
	if err != nil {
		t.Fatalf("focused edit: %v", err)
	}
	check("focused edit", edit.OutcomeV2, "updated")

	// A tier change needs a human approver; deferred is already the state, so nothing
	// changes and the call reports already_exists rather than a false updated.
	approver := ContextActor{ID: "hana", Approver: true, Kind: PrincipalHuman}
	tier, err := SetMemoryTier(dir, ws, e.ID, "deferred", "stay deferred", approver)
	if err != nil {
		t.Fatalf("tier: %v", err)
	}
	check("tier already deferred", tier.OutcomeV2, "already_exists")

	// Retiring is a lifecycle change, so updated; restoring likewise.
	retired, err := RetireContext(dir, ws, e.ID, "done with it", approver)
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	check("retire", retired.OutcomeV2, "updated")
	restored, err := RestoreContext(dir, ws, e.ID, "needed again", approver)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	check("restore", restored.OutcomeV2, "updated")

	// A principal re-casting its own identical verdict replaces the same vote row and
	// moves no tally or state, so the call changed nothing: already_exists, not updated.
	// It is shown on a fresh pending entry, where the second vote certainly moves nothing
	// (one vote toward a two-agent gate settles no state).
	second := rememberAs(t, dir, ws, ContextActor{ID: "author"}, "another fact about the build")
	firstVote, err := VerifyContext(dir, ws, second.ID, "peer-1", true, "")
	if err != nil {
		t.Fatalf("first vote: %v", err)
	}
	check("first vote", firstVote.OutcomeV2, "updated")
	repeat, err := VerifyContext(dir, ws, second.ID, "peer-1", true, "")
	if err != nil {
		t.Fatalf("repeat vote: %v", err)
	}
	check("repeat vote changed nothing", repeat.OutcomeV2, "already_exists")
	// A new note is a new vote (it changes what the row records), so it reports updated.
	restamped, err := VerifyContext(dir, ws, second.ID, "peer-1", true, "re-read the file")
	if err != nil {
		t.Fatalf("restamped vote: %v", err)
	}
	check("restamped vote", restamped.OutcomeV2, "updated")

	// A report is a different write path from a verdict: it upserts an outcomes row and
	// leaves the tally alone. The first report changes the row, a repeat of the same
	// report changes nothing, and a different one changes it again.
	reported, err := VerifyContextOutcome(dir, ws, second.ID, ContextActor{ID: "peer-2"},
		VerifyRequest{Outcome: OutcomeHelpful, Note: "used it"})
	if err != nil {
		t.Fatalf("first report: %v", err)
	}
	check("first report", reported.OutcomeV2, "updated")
	sameReport, err := VerifyContextOutcome(dir, ws, second.ID, ContextActor{ID: "peer-2"},
		VerifyRequest{Outcome: OutcomeHelpful, Note: "used it"})
	if err != nil {
		t.Fatalf("repeat report: %v", err)
	}
	check("repeat report changed nothing", sameReport.OutcomeV2, "already_exists")
	otherReport, err := VerifyContextOutcome(dir, ws, second.ID, ContextActor{ID: "peer-2"},
		VerifyRequest{Outcome: OutcomeMisleading, Note: "out of date"})
	if err != nil {
		t.Fatalf("changed report: %v", err)
	}
	check("changed report", otherReport.OutcomeV2, "updated")

	// Retiring promoted memory casts a retract verdict rather than archiving directly. A
	// repeat of the same retract below quorum upserts the same vote row and moves no
	// tally or state, so it reports already_exists rather than an inferred updated.
	retractable := promoted(t, dir, ws, "author", "retire this by verdict")
	retireVoter := ContextActor{ID: "peer-3", Verifier: true}
	firstRetire, err := RetireContext(dir, ws, retractable.ID, "no longer true", retireVoter)
	if err != nil {
		t.Fatalf("first retire verdict: %v", err)
	}
	check("first retire verdict", firstRetire.OutcomeV2, "updated")
	repeatRetire, err := RetireContext(dir, ws, retractable.ID, "no longer true", retireVoter)
	if err != nil {
		t.Fatalf("repeat retire verdict: %v", err)
	}
	check("repeat retire verdict changed nothing", repeatRetire.OutcomeV2, "already_exists")

	// An expiry-only edit sets the expiry without a revision. The stored expiry is the
	// store's canonical text, not the caller's, so the first edit (a real change) is
	// updated and the identical repeat (nothing written) is already_exists.
	expiring := rememberAs(t, dir, ws, ContextActor{ID: "author"}, "expires with the release")
	firstExpiry, err := EditContext(dir, ws, expiring.ID, EditRequest{
		BaseRevision: headRevision(t, dir, ws, expiring.ID), Reason: "short-lived", Expires: "2099-01-02T00:00:00Z",
	}, ContextActor{ID: "author"})
	if err != nil {
		t.Fatalf("first expiry edit: %v", err)
	}
	check("first expiry edit", firstExpiry.OutcomeV2, "updated")
	repeatExpiry, err := EditContext(dir, ws, expiring.ID, EditRequest{
		BaseRevision: headRevision(t, dir, ws, expiring.ID), Reason: "same again", Expires: "2099-01-02T00:00:00Z",
	}, ContextActor{ID: "author"})
	if err != nil {
		t.Fatalf("repeat expiry edit: %v", err)
	}
	check("repeat expiry edit changed nothing", repeatExpiry.OutcomeV2, "already_exists")
}
