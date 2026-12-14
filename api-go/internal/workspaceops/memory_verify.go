package workspaceops

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"maps"
	"strings"
	"time"

	"xmustard/api-go/internal/govstore"
)

// VerifyContext records an authenticated agent's verdict. See VerifyContextAs.
func VerifyContext(dataDir, workspaceID, entryID, agent string, approve bool, note string) (*ContextEntry, error) {
	return VerifyContextAs(dataDir, workspaceID, entryID, ContextActor{ID: agent}, approve, note)
}

// VerifyContextAs records voter's approve or reject on an entry's served revision. See
// VerifyContextOutcome.
func VerifyContextAs(dataDir, workspaceID, entryID string, voter ContextActor, approve bool, note string) (*ContextEntry, error) {
	outcome := OutcomeReject
	if approve {
		outcome = OutcomeApprove
	}
	return VerifyContextOutcome(dataDir, workspaceID, entryID, voter, VerifyRequest{Outcome: outcome, Note: note})
}

// Verify outcomes. approve, reject, retract and duplicate_of are votes on a revision;
// helpful, misleading and stale_harm report how a served memory worked out for the
// caller (PAR-GOV-16) and never change its verification.
const (
	OutcomeApprove     = "approve"
	OutcomeReject      = "reject"
	OutcomeRetract     = "retract"
	OutcomeDuplicateOf = "duplicate_of"
	OutcomeHelpful     = govstore.OutcomeHelpful
	OutcomeMisleading  = govstore.OutcomeMisleading
	OutcomeStaleHarm   = govstore.OutcomeStaleHarm
)

// verifyCall is one verify outcome being applied inside the store transaction.
type verifyCall struct {
	dataDir, workspaceID, root string
	entry                      govstore.Entry
	view                       ContextEntry
	voter                      ContextActor
	actor                      govstore.Actor
	req                        VerifyRequest
}

// verifyOutcomes applies each outcome. newlyBaselined reports a promotion that captured
// a drift baseline.
var verifyOutcomes = map[string]func(context.Context, govstore.Tx, verifyCall) (ContextEntry, bool, error){
	OutcomeApprove:     castVote(govstore.VerdictApprove),
	OutcomeReject:      castVote(govstore.VerdictReject),
	OutcomeRetract:     castVote(govstore.VerdictRetract),
	OutcomeDuplicateOf: castVote(govstore.VerdictDuplicateOf),
	OutcomeHelpful:     reportOutcome,
	OutcomeMisleading:  reportOutcome,
	OutcomeStaleHarm:   reportOutcome,
}

// verifyOutcomeNames lists the outcomes for error messages.
const verifyOutcomeNames = "approve, reject, retract, duplicate_of, helpful, misleading or stale_harm"

func castVote(verdict string) func(context.Context, govstore.Tx, verifyCall) (ContextEntry, bool, error) {
	return func(ctx context.Context, tx govstore.Tx, c verifyCall) (ContextEntry, bool, error) {
		return castVerdict(ctx, tx, c.dataDir, c.workspaceID, c.root, c.entry, c.view, c.voter, c.actor, govstore.VoteInput{
			EntryID: c.entry.ID, Revision: c.req.Revision, Verdict: verdict, Target: c.req.Target, Note: c.req.Note,
			EvidenceHandle: c.req.EvidenceHandle,
		})
	}
}

// reportOutcome records the caller's feedback on the served revision; the event carries
// the evidence it cites through the actor's provenance.
func reportOutcome(ctx context.Context, tx govstore.Tx, c verifyCall) (ContextEntry, bool, error) {
	if c.req.Revision != 0 || c.req.Target != "" {
		return ContextEntry{}, false, fmt.Errorf("%s reports on the served revision and takes no revision or target: %w",
			c.req.Outcome, ErrInvalidInput)
	}
	if _, err := tx.RecordOutcome(ctx, govstore.OutcomeInput{EntryID: c.entry.ID, Outcome: c.req.Outcome, Note: c.req.Note}, c.actor); err != nil {
		return ContextEntry{}, false, err
	}
	out, err := entryAfter(ctx, tx, c.workspaceID, c.entry.ID)
	return out, false, err
}

// VerifyRequest is one verify outcome. Revision 0 votes on the served revision; the
// number of a pending revision votes on that edit. retract and the feedback outcomes
// apply to the served revision only. Target names the entry a duplicate_of vote points
// to. EvidenceHandle is evidence the verdict rests on, checked when it is cast.
type VerifyRequest struct {
	Outcome        string
	Revision       int64
	Note           string
	Target         string
	EvidenceHandle string
}

// NormalizeVerifyOutcome is the outcome VerifyContextOutcome applies for raw: trimmed,
// lower case, approve when blank. An unknown outcome is invalid input.
func NormalizeVerifyOutcome(raw string) (string, error) {
	outcome := fallbackString(strings.ToLower(strings.TrimSpace(raw)), OutcomeApprove)
	if _, ok := verifyOutcomes[outcome]; !ok {
		return "", fmt.Errorf("outcome %q is not %s: %w", raw, verifyOutcomeNames, ErrInvalidInput)
	}
	return outcome, nil
}

// VerifyContextOutcome records voter's verdict and settles what it decides. Distinct
// principals only: a principal's new verdict on a revision replaces its earlier one, so
// one agent cannot satisfy a multi-agent gate by voting twice, and under the
// owner-distinct policy two tokens of one owner cannot verify each other's memory. A
// vote on the served revision re-promotes or demotes the entry; a vote on a pending
// revision accepts or rejects that edit once its quorum is reached, and the result
// carries the diff it voted on; a retract takes the entry out of recall once enough
// distinct principals retract it. The vote re-gates an entry the open-mode identity
// wrote for the kind of write it is (regatedRequirement). A cited evidence handle must
// be readable by the voter at vote time, and secrets are redacted from the note. The
// whole read-vote-reconcile runs in one store transaction, so concurrent votes from any
// process are never lost.
func VerifyContextOutcome(dataDir, workspaceID, entryID string, voter ContextActor, req VerifyRequest) (*ContextEntry, error) {
	if err := validateSafeID("workspace", workspaceID); err != nil {
		return nil, err
	}
	if err := validateSafeID("entry", entryID); err != nil {
		return nil, err
	}
	agent := strings.TrimSpace(voter.ID)
	if agent == "" {
		return nil, fmt.Errorf("agent is required")
	}
	var err error
	if req.Outcome, err = NormalizeVerifyOutcome(req.Outcome); err != nil {
		return nil, err
	}
	apply := verifyOutcomes[req.Outcome]
	if req.Revision < 0 {
		return nil, fmt.Errorf("revision must be positive: %w", ErrInvalidInput)
	}
	if req.Target = strings.TrimSpace(req.Target); req.Target != "" {
		if err := validateSafeID("target entry", req.Target); err != nil {
			return nil, err
		}
	}
	voter, err = bindProvenance(dataDir, workspaceID, voter, []string{req.EvidenceHandle}, "")
	if err != nil {
		return nil, err
	}
	req.EvidenceHandle = strings.TrimSpace(req.EvidenceHandle)
	var red ingestRedaction
	red.scrub(&req.Note)
	ctx := context.Background()
	c := verifyCall{dataDir: dataDir, workspaceID: workspaceID, root: contextRoot(dataDir, workspaceID), voter: voter, req: req}
	c.actor = voter.storeActor(c.root)
	var out ContextEntry
	var promoted bool
	// A repeated verdict or report (the same verdict, note and target from the same
	// principal on the same revision) upserts the same row and leaves the tally and the
	// entry exactly as they were: the call records an audit event and nothing else. The
	// signatures around the write say so, and the result reports already_exists instead
	// of an inferred updated (WS-N23: never inferred success).
	var before, after string
	err = governanceUpdate(ctx, dataDir, workspaceID, func(tx govstore.Tx) error {
		var err error
		if c.entry, c.view, err = loadEntryTx(ctx, tx, workspaceID, entryID); err != nil {
			return err
		}
		if before, err = verifyMutationSignature(ctx, tx, entryID, req.Revision, c.actor.Principal); err != nil {
			return err
		}
		if out, promoted, err = apply(ctx, tx, c); err != nil {
			return err
		}
		after, err = verifyMutationSignature(ctx, tx, entryID, req.Revision, c.actor.Principal)
		return err
	})
	if err != nil {
		return nil, err
	}
	// A peer verifies an entry it may not otherwise read: a private proposal is verified
	// BY peers or it could never be promoted, so the verdict is allowed and must be. What
	// is not allowed is the author's OWN WORDS coming back. Title, Description, Topic,
	// Tags and Paths are all author-supplied text, so they are withheld from anyone but
	// the author; the id, state, revision, tally, kind and the verdict itself stay,
	// because the peer needs them to record an honest vote and Kind is a closed set the
	// store assigns rather than prose (round 4, r4-6, after the triage check).
	if !samePrincipal(out.Source, voter.ID) {
		out.Title, out.Description, out.Topic = "", "", ""
		out.Tags, out.Paths, out.StalePaths, out.StaleAnchors = nil, nil, nil, nil
		out.SearchTokens = nil
		// A refused promotion names WHAT changed (WS-N21). The paths and anchors are
		// the author's own metadata, so a peer sees the refusal, the current fingerprint
		// and the approvals to re-cast, but not the evidence set it came from.
		if out.RePropose != nil {
			out.RePropose.Paths, out.RePropose.Anchors = nil, nil
		}
	}
	if promoted {
		afterBaseline(dataDir, workspaceID, out)
	}
	if before == after {
		// Nothing moved: the principal re-cast its own identical verdict or report, so the
		// vote row was overwritten with the same values and the tally, state and revision
		// are exactly as they were. The audit event was recorded, but the entry did not
		// change, so the result says so.
		out.OutcomeV2 = OutcomeAlreadyExists
	}
	markMutationOutcome(&out)
	red.annotate(&out)
	return &out, nil
}

// verifyMutationSignature is the state a verify write leaves behind, as one string: the
// entry's status, promotion, verification mode, lifecycle, revision, head, updated time
// and drift flags, its tally on the served revision and on the revision the request
// names (when a pending one), and the caller's own vote (verdict, note, target, digest,
// evidence) or outcome report. Two equal signatures around a verify mean the call
// changed nothing.
func verifyMutationSignature(ctx context.Context, tx govstore.Tx, entryID string, revision int64, principal string) (string, error) {
	e, err := tx.GetEntry(ctx, entryID)
	if err != nil {
		return "", err
	}
	served, err := tallySignature(ctx, tx, entryID, 0)
	if err != nil {
		return "", err
	}
	pending := served
	if revision != 0 && revision != e.Revision {
		if pending, err = tallySignature(ctx, tx, entryID, revision); err != nil {
			return "", err
		}
	}
	votes, err := tx.ListVotes(ctx, entryID, revision)
	if err != nil {
		return "", err
	}
	var mine string
	for _, v := range votes {
		if strings.EqualFold(strings.TrimSpace(v.Principal), strings.TrimSpace(principal)) {
			// The evidence fingerprint is part of the signature: re-casting the same
			// verdict after the evidence moved restamps it, which is a real change even
			// though the verdict, note and digest are the same.
			mine = "vote:" + v.Verdict + "\x00" + v.Note + "\x00" + v.Target + "\x00" + v.ContentDigest +
				"\x00" + v.EvidenceFingerprint + "\x00" + v.EvidenceHandle
		}
	}
	outcomes, err := tx.ListOutcomes(ctx, entryID)
	if err != nil {
		return "", err
	}
	for _, o := range outcomes {
		if strings.EqualFold(strings.TrimSpace(o.Principal), strings.TrimSpace(principal)) {
			mine += "|outcome:" + o.Outcome + "\x00" + o.Note
		}
	}
	return fmt.Sprintf("%s|%t|%s|%s|%d|%d|%d|%s|%t|%s|%s|%s|%s",
		e.Status, e.Promoted, e.VerificationMode, e.Lifecycle, e.Revision, e.HeadRevision, e.RequiredVerifications,
		e.UpdatedAt, e.NeedsReverify, e.StaleSince, served, pending, mine), nil
}

// tallySignature renders one revision's tally as a comparable string.
func tallySignature(ctx context.Context, tx govstore.Tx, entryID string, revision int64) (string, error) {
	t, err := tx.Tally(ctx, entryID, revision)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d/%d/%d/%d/%d/%d", t.Approvals, t.Rejections, t.PeerApprovals, t.PeerRejections,
		t.Retractions, t.Duplicates), nil
}

// castVerdict records one verdict inside tx and settles what it decides (see
// VerifyContextOutcome). newlyBaselined reports a promotion that captured a baseline.
func castVerdict(ctx context.Context, tx govstore.Tx, dataDir, workspaceID, root string, e govstore.Entry,
	ce ContextEntry, voter ContextActor, actor govstore.Actor, in govstore.VoteInput) (ContextEntry, bool, error) {
	onPending := in.Revision != 0 && in.Revision != e.Revision
	if onPending && in.Verdict == govstore.VerdictRetract {
		return ContextEntry{}, false, fmt.Errorf("retract applies to the served revision %d, not revision %d: %w",
			e.Revision, in.Revision, ErrInvalidInput)
	}
	if onPending && in.Revision != e.HeadRevision {
		return ContextEntry{}, false, &govstore.ConflictError{EntryID: in.EntryID, BaseRevision: in.Revision,
			CurrentRevision: e.Revision, CurrentDigest: e.ContentDigest, HeadRevision: e.HeadRevision,
			Reason: "only the served revision or the pending head revision takes votes"}
	}
	if err := checkOwnerDistinct(ctx, tx, dataDir, e, in, voter); err != nil {
		return ContextEntry{}, false, err
	}
	// a delegated principal's vote is refused here, before it is recorded (WS-N13); the
	// lifecycle-relevant check stays alongside the other count-affecting guards, ahead of
	// the evidence stamp, so a refused vote reads no anchor content
	if ownerBoundVerdicts[in.Verdict] {
		if err := checkDelegationDistinct(ctx, tx, dataDir, workspaceID, e, in, voter); err != nil {
			return ContextEntry{}, false, err
		}
	}
	// An approve binds to the evidence it rests on (WS-N21): the revision it votes on,
	// the entry's anchors and the content hash of every path anchor, stamped in this
	// transaction so the promotion can re-read and compare them.
	rev := in.Revision
	if rev == 0 {
		rev = e.Revision
	}
	if err := stampApprovalEvidence(ctx, tx, root, in.EntryID, rev, &in); err != nil {
		return ContextEntry{}, false, err
	}
	if _, err := tx.RecordVote(ctx, in, actor); err != nil {
		return ContextEntry{}, false, err
	}
	requireMulti, threshold := contextDefaults(dataDir)
	if err := regate(ctx, tx, ce, voter.OpenMode, requireMulti, threshold, actor); err != nil {
		return ContextEntry{}, false, err
	}
	if onPending {
		diff, err := revisionDiff(ctx, tx, in.EntryID, e.Revision, in.Revision)
		if err != nil {
			return ContextEntry{}, false, err
		}
		out, promoted, err := settleRevision(ctx, tx, workspaceID, in.EntryID, in.Revision, threshold, root, actor)
		out.Diff = diff
		if out.RePropose != nil {
			// Accepting the revision promoted nothing: the evidence an approval rested on
			// changed, so settleEntry recorded one re_propose event and left the entry as
			// it was (WS-N21).
			promoted = false
		}
		return out, promoted, err
	}
	out, promoted, err := settleEntry(ctx, tx, workspaceID, in.EntryID, threshold, root, actor)
	if out.RePropose != nil {
		// The promotion was refused because an approval's evidence changed. The vote
		// that triggered the settle is kept (one re_propose event is written); the
		// refusal carries the drift to the caller instead of promoting.
		return out, false, nil
	}
	if err == nil && in.Verdict == govstore.VerdictApprove {
		var cleared bool
		if cleared, err = reverifyOnApprove(ctx, tx, root, e, ce, voter, actor); cleared {
			out.NeedsReverify, out.StaleSince, out.StaleCommit, out.StaleAnchors = false, "", "", nil
			promoted = true // re-baselined: the symbol anchors follow the commit, like a promotion's
		}
	}
	if move, ok := onQuorum[in.Verdict]; ok && err == nil {
		return move(ctx, tx, workspaceID, out, in, actor)
	}
	return out, promoted, err
}

// onQuorum are the lifecycle moves a served-revision verdict makes once as many distinct
// principals as the entry's gate requires have cast it.
var onQuorum = map[string]func(ctx context.Context, tx govstore.Tx, workspaceID string, ce ContextEntry,
	in govstore.VoteInput, actor govstore.Actor) (ContextEntry, bool, error){
	govstore.VerdictRetract:     retractOnQuorum,
	govstore.VerdictDuplicateOf: mergeOnQuorum,
}

// retractOnQuorum retracts an entry once as many distinct principals have retracted its
// served revision as its gate requires. A retracted entry leaves recall, keeps its
// history and can be restored by an admin, after which it must be verified again.
func retractOnQuorum(ctx context.Context, tx govstore.Tx, workspaceID string, ce ContextEntry, in govstore.VoteInput,
	actor govstore.Actor) (ContextEntry, bool, error) {
	tally, err := tx.Tally(ctx, ce.ID, 0)
	if err != nil {
		return ContextEntry{}, false, err
	}
	if tally.Retractions < max(ce.RequiredVerifications, 1) {
		return ce, false, nil
	}
	if _, err := tx.Transition(ctx, ce.ID, govstore.TransitionInput{To: govstore.LifecycleRetracted, Reason: in.Note}, actor); err != nil {
		return ContextEntry{}, false, err
	}
	out, err := entryAfter(ctx, tx, workspaceID, ce.ID)
	return out, false, err
}

// mergeOnQuorum merges an entry into the target of its duplicate_of verdicts once as many
// distinct principals as its gate requires named that target on its served revision
// (PAR-GOV-03). The merged entry is kept and hidden: recall(include_merged) shows it
// when it had been promoted, and a restore brings it back unverified. The target must
// be served memory, or the merge would hide the entry behind unverified or retired
// text, so a verdict naming any other target is refused. Dedupe never launders
// quarantine: a quarantined duplicate passes its mark to the survivor, and a core
// survivor, which may not hold one, refuses the merge.
func mergeOnQuorum(ctx context.Context, tx govstore.Tx, workspaceID string, ce ContextEntry, in govstore.VoteInput,
	actor govstore.Actor) (ContextEntry, bool, error) {
	target, _, err := loadEntryTx(ctx, tx, workspaceID, in.Target)
	if err != nil {
		return ContextEntry{}, false, err
	}
	if now := time.Now(); !target.Served(now) {
		return ContextEntry{}, false, fmt.Errorf("duplicate_of target %s is %s, not served memory: name the served entry "+
			"as the target and the other as its duplicate: %w", in.Target, entryState(target, now), ErrInvalidInput)
	}
	votes, err := tx.ServedVotes(ctx, []string{ce.ID})
	if err != nil {
		return ContextEntry{}, false, err
	}
	named := 0
	for _, v := range votes[ce.ID] {
		if v.Verdict == govstore.VerdictDuplicateOf && v.Target == in.Target {
			named++
		}
	}
	if named < max(ce.RequiredVerifications, 1) {
		return ce, false, nil
	}
	if err := markQuarantined(ctx, tx, target, ce.Quarantine, actor); err != nil {
		return ContextEntry{}, false, err
	}
	if _, err := tx.Transition(ctx, ce.ID, govstore.TransitionInput{To: govstore.LifecycleMerged, Target: in.Target,
		Reason: fallbackString(in.Note, "duplicate of "+in.Target)}, actor); err != nil {
		return ContextEntry{}, false, err
	}
	out, err := entryAfter(ctx, tx, workspaceID, ce.ID)
	return out, false, err
}

// entryState names e's state in a message: its rank state, else its lifecycle, else the
// status of an active entry recall never ranks (a rejected one).
func entryState(e govstore.Entry, now time.Time) string {
	lifecycle := e.Lifecycle
	if lifecycle == govstore.LifecycleActive {
		lifecycle = ""
	}
	return cmp.Or(e.RankState(now), lifecycle, e.Status)
}

// settleEntry re-derives an entry's status and promotion from the votes on its served
// revision (reconcileEntry), labels a promoted entry with the store's trust rule
// (govstore.VerificationMode), and records both. An entry promoted without a drift
// baseline gets one captured now; newlyBaselined reports that, so the caller can boost
// its paths in the feedback layer after the commit.
//
// A proposal's requested interval start (remember(valid_from), PAR-PROV-02) waits in its
// metadata until it is promoted, because the promotion may be a later verifier's: on the
// transition to promoted the start is passed to the store, which takes it only then and
// never moves a start already recorded, and the waiting metadata is cleared in the same
// transaction. The returned entry carries the store's own start, so a caller sees the
// interval it asked for.
func settleEntry(ctx context.Context, tx govstore.Tx, workspaceID, entryID string, threshold int, root string,
	actor govstore.Actor) (out ContextEntry, newlyBaselined bool, err error) {
	e0, ce, err := loadEntryTx(ctx, tx, workspaceID, entryID)
	if err != nil {
		return ContextEntry{}, false, err
	}
	served, err := tx.GetRevision(ctx, entryID, e0.Revision)
	if err != nil {
		return ContextEntry{}, false, err
	}
	reconcileEntry(&ce, served.Author)
	ce.VerificationMode = ""
	if ce.Promoted {
		tally, err := tx.Tally(ctx, entryID, 0)
		if err != nil {
			return ContextEntry{}, false, err
		}
		ce.VerificationMode = govstore.VerificationMode(tally, ce.RequiredVerifications, threshold)
	}
	if ce.Promoted && !e0.Promoted {
		// The promotion transition rests on the evidence its approvals read (WS-N21).
		// Re-read it in this same transaction, so a change between the approvals and now
		// refuses the transition instead of promoting code nobody checked. The refusal
		// is recorded as one re_propose event, the entry is left exactly as it was, and
		// its approvals are kept: re-casting a stale one replaces it and the next settle
		// can promote. An entry already promoted is not re-checked here; drift-on-recall
		// and re-verification cover it, so an ordinary vote never demotes it.
		drift, err := checkPromotionEvidence(ctx, tx, root, e0, ce, served.Author)
		if err != nil {
			return ContextEntry{}, false, err
		}
		if drift != nil {
			if err := refusePromotion(ctx, tx, workspaceID, e0, actor, drift); err != nil {
				return ContextEntry{}, false, err
			}
			out, err := entryAfter(ctx, tx, workspaceID, entryID)
			out.RePropose = drift
			return out, false, err
		}
	}
	promo := govstore.Promotion{Status: ce.Status, Promoted: ce.Promoted, VerificationMode: ce.VerificationMode}
	pendingStart := e0.Metadata[validFromKey]
	if ce.Promoted && !e0.Promoted {
		promo.ValidFrom = pendingStart // the proposal's backdated start, taken on the transition only
	}
	e, err := tx.SetPromotion(ctx, entryID, promo, actor)
	if err != nil {
		return ContextEntry{}, false, err
	}
	ce.ValidFrom, ce.ValidFromCommit = e.ValidFrom, e.ValidFromCommit
	if ce.Promoted && !e0.Promoted && pendingStart != "" {
		// the waiting start has done its work; keep the metadata a served memory needs small
		meta := maps.Clone(e.Metadata)
		delete(meta, validFromKey)
		if _, err := tx.SetClassification(ctx, entryID, govstore.Classification{Kind: e.Kind, Topic: e.Topic,
			Tags: e.Tags, Metadata: meta}, actor); err != nil {
			return ContextEntry{}, false, err
		}
	}
	ce.UpdatedAt = e.UpdatedAt
	if ce.Promoted {
		if err := applySupersession(ctx, tx, e, actor); err != nil {
			return ContextEntry{}, false, err
		}
		ce.Supersedes = nil
	}
	if ce.Promoted && len(ce.PathHashes) == 0 {
		// just promoted: snapshot the referenced files so drift-on-recall has a baseline.
		ce.PathHashes = capturePathHashes(root, ce.Paths)
		if err := tx.SetBaselines(ctx, entryID, pathBaselines(ce.PathHashes), actor.HeadSHA, actor); err != nil {
			return ContextEntry{}, false, err
		}
		newlyBaselined = true
	}
	ce.ContentDigest = ""
	return ce, newlyBaselined, nil
}

// regate records the gate regatedRequirement gives the entry for this write.
func regate(ctx context.Context, tx govstore.Tx, ce ContextEntry, openModeWrite, requireMulti bool, threshold int,
	actor govstore.Actor) error {
	n := regatedRequirement(&ce, openModeWrite, requireMulti, threshold)
	if n == ce.RequiredVerifications {
		return nil
	}
	_, err := tx.SetRequiredVerifications(ctx, ce.ID, n, actor)
	return err
}

// recordVerifyFeedback boosts a newly promoted entry's paths in the agent-feedback
// layer. The boost is a best-effort ranking signal, so a failure is logged rather
// than failing the memory write that promoted the entry.
func recordVerifyFeedback(dataDir, workspaceID, entryID string, paths []string) {
	if err := RecordFeedback(dataDir, workspaceID, "verify", paths); err != nil {
		log.Printf("feedback: verify boost for workspace %s entry %s failed: %v", workspaceID, entryID, err)
	}
}

// distinctApprovals counts unique agents that approved (latest verdict per agent).
// excluded agents' votes are dropped from the tally — used to stop an author from
// self-approving toward a multi-agent threshold.
func distinctApprovals(verifications []ContextVerification, excluded ...string) (approvals, rejections int) {
	skip := map[string]bool{}
	for _, a := range excluded {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			skip[a] = true
		}
	}
	for agent, approve := range latestVerdicts(verifications) {
		switch {
		case skip[agent]:
			// an author's own vote does not count toward a multi-agent gate
		case approve:
			approvals++
		default:
			rejections++
		}
	}
	return approvals, rejections
}

// reconcileEntry promotes or demotes an entry from its verifications and threshold.
// revisionAuthor wrote the served content (the proposer, or the editor of a rewrite).
func reconcileEntry(entry *ContextEntry, revisionAuthor string) {
	// In multi-agent mode (threshold > 1) neither the entry's author nor the author of
	// the served revision counts as one of the required verifiers, matching the store's
	// peer rule; single-agent mode (threshold 1) is the operator opting out, so the
	// author's self-assertion is allowed to promote.
	var excluded []string
	if entry.RequiredVerifications > 1 {
		excluded = []string{entry.Source, revisionAuthor}
	}
	approvals, rejections := distinctApprovals(entry.Verifications, excluded...)
	switch {
	case rejections >= entry.RequiredVerifications && rejections > 0:
		entry.Status = "rejected"
		entry.Promoted = false
	case approvals >= entry.RequiredVerifications || openModeAssertionStands(entry):
		// A self-asserted open-mode entry stays promoted while authenticated peers
		// build a quorum, so approving it never hides it; any dissent removes that basis.
		entry.Status = "verified"
		entry.Promoted = true
	default:
		entry.Status = "pending"
		entry.Promoted = false
	}
}

// openModeAssertionStands reports whether an entry the open-mode identity wrote still
// rests on that identity's own word: it approved the current content (an edit starts a
// new revision with no votes), nobody has dissented since, and the proposal did not ask
// for peer verification. Such an entry is promoted as self_asserted_open_mode until a
// full peer quorum upgrades it.
func openModeAssertionStands(e *ContextEntry) bool {
	if e.RequireVerification || !IsOpenModeIdentity(e.Source) {
		return false
	}
	asserted := false
	for agent, approve := range latestVerdicts(e.Verifications) {
		if !approve {
			return false
		}
		asserted = asserted || agent == OpenModeIdentity
	}
	return asserted
}

// regatedRequirement is the quorum of an entry the open-mode identity wrote for the
// write happening now, because open mode is a property of each write. An open-mode
// write gets the single-assertion gate ProposeContext gives an open-mode proposal
// (unless it asked for peer verification), so entries that older builds left pending
// can still be asserted. An authenticated write raises a single-assertion gate to the
// workspace quorum, so once tokens exist no single principal can reject, rewrite and
// re-promote open-mode memory alone. Entries proposed under authentication keep the
// gate they were proposed with.
func regatedRequirement(e *ContextEntry, openModeWrite, requireMulti bool, threshold int) int {
	switch {
	case !IsOpenModeIdentity(e.Source):
		return e.RequiredVerifications
	case openModeWrite && !e.RequireVerification:
		return 1
	case !openModeWrite && e.RequiredVerifications <= 1 && (requireMulti || e.RequireVerification):
		return max(threshold, 1)
	}
	return e.RequiredVerifications
}

// latestVerdicts returns each distinct agent's latest verdict, keyed case-insensitively.
func latestVerdicts(verifications []ContextVerification) map[string]bool {
	latest := map[string]bool{}
	for _, v := range verifications {
		if agent := strings.ToLower(strings.TrimSpace(v.Agent)); agent != "" {
			latest[agent] = v.Approve
		}
	}
	return latest
}
