package workspaceops

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"xmustard/api-go/internal/govstore"
)

// Promotion-time evidence fingerprints (WS-N21, PAR-PROV-03).
//
// A verdict already binds to the revision it was cast on, and to that revision's
// content digest, but not to the evidence around that content: the files the memory is
// anchored to, and their content, can change while a proposal waits for its peers, and
// the kernel then promotes it as if every approver had checked the code as it is now.
//
// An approve vote therefore carries a digest of the exact evidence set it rested on
// (the revision digest, the entry's anchors and the content hash of every path the
// entry anchors), and the promotion re-reads that set inside its own write transaction
// and compares. When an approval no longer matches, the promotion is refused with the
// re_propose outcome, the current fingerprint and what changed. The votes are kept, so
// re-casting the stale approvals is enough to promote. A vote cast before this build
// carries no fingerprint: it is never silently treated as fresh, so a promotion resting
// on it answers the same refusal and names it as a legacy approval.
//
// The fingerprint is separate from N6 writer fencing: fencing refuses a stale writer,
// this refuses a promotion whose evidence moved. Both are checked inside the same
// transaction, so a concurrent writer serializes behind one or the other.

// OutcomeRePropose names a promotion refused because the evidence its approvals rested
// on changed (WS-N21).
const OutcomeRePropose = "re_propose"

// Bounds on one vote's evidence manifest. The manifest is a few lines per path and
// anchor; the bound keeps a vote row (and the file reads it costs) small whatever an
// entry anchors. Path anchors are hashed first, then the remaining anchors, so a set
// over the bound still fingerprints the files the memory is about.
const (
	maxEvidenceManifestBytes = 16 << 10
	maxEvidencePathHashes    = 32
)

// EvidenceDrift says why a promotion was refused (WS-N21): the fingerprint the
// evidence now hashes to, the paths and anchors whose state changed since an approval,
// and the approvals that no longer match (or predate fingerprints). It carries hashes
// and names only, never file content.
type EvidenceDrift struct {
	// CurrentFingerprint is the digest of the evidence set as the promotion read it.
	CurrentFingerprint string   `json:"current_fingerprint"`
	Paths              []string `json:"paths,omitempty"`
	Anchors            []string `json:"anchors,omitempty"`
	// Approvals are the principals whose approval no longer matches the evidence.
	Approvals []string `json:"approvals,omitempty"`
	// LegacyApprovals are the approving principals whose vote predates fingerprints:
	// they must re-approve before the promotion can rest on them.
	LegacyApprovals []string `json:"legacy_approvals,omitempty"`
}

// evidenceManifest renders the canonical evidence set of one revision of an entry: the
// revision and its content digest, the content hash of every path anchor, and the rest
// of the anchor set. The rendering is deterministic (sorted, deduplicated) and bounded,
// so the same evidence always hashes to the same fingerprint and an over-large set is
// truncated the same way on both sides of the comparison.
func evidenceManifest(root string, rev int64, digest string, anchors []govstore.Anchor) string {
	var b strings.Builder
	fmt.Fprintf(&b, "revision %d %s\n", rev, digest)
	size := b.Len()
	add := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if size+len(line)+1 > maxEvidenceManifestBytes {
			return
		}
		b.WriteString(line)
		b.WriteByte('\n')
		size += len(line) + 1
	}
	sorted := make([]govstore.Anchor, len(anchors))
	copy(sorted, anchors)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Kind != sorted[j].Kind {
			return sorted[i].Kind < sorted[j].Kind
		}
		if sorted[i].Value != sorted[j].Value {
			return sorted[i].Value < sorted[j].Value
		}
		return sorted[i].SymbolUID < sorted[j].SymbolUID
	})
	hashed := 0
	for _, a := range sorted {
		if a.Kind != govstore.AnchorPath {
			continue
		}
		if hashed >= maxEvidencePathHashes {
			break
		}
		// A path that cannot be read is baselined as missing, on both sides: the
		// fingerprint must not depend on whether hashing happened to succeed.
		h := pathMissingSentinel
		if root != "" {
			if got, ok := hashFileContent(root, a.Value); ok {
				h = got
			}
		}
		add("path %s %s", a.Value, h)
		hashed++
	}
	for _, a := range sorted {
		if a.Kind == govstore.AnchorPath {
			continue // already covered by its content hash
		}
		add("anchor %s %s %s", a.Kind, a.Value, a.SymbolUID)
	}
	return b.String()
}

// manifestDrift reports which paths and anchors differ between two manifests. Lines
// name their key, so a changed side is reported once however many times it moved.
func manifestDrift(was, now string) (paths, anchors []string) {
	parse := func(m string) (map[string]string, map[string]string) {
		p, a := map[string]string{}, map[string]string{}
		for _, line := range strings.Split(m, "\n") {
			if line == "" {
				continue
			}
			fields := strings.SplitN(line, " ", 3)
			switch fields[0] {
			case "path":
				if len(fields) == 3 {
					p[fields[1]] = line
				}
			case "anchor":
				key := strings.TrimSpace(fields[1] + " " + fields[2])
				a[key] = line
			}
		}
		return p, a
	}
	wasPaths, wasAnchors := parse(was)
	nowPaths, nowAnchors := parse(now)
	for _, key := range slices.Sorted(maps.Keys(nowPaths)) {
		if wasPaths[key] != nowPaths[key] {
			paths = append(paths, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(wasPaths)) {
		if _, ok := nowPaths[key]; !ok && !slices.Contains(paths, key) {
			paths = append(paths, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(nowAnchors)) {
		if wasAnchors[key] != nowAnchors[key] {
			anchors = append(anchors, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(wasAnchors)) {
		if _, ok := nowAnchors[key]; !ok && !slices.Contains(anchors, key) {
			anchors = append(anchors, key)
		}
	}
	return paths, anchors
}

// stampApprovalEvidence binds an approve vote to the evidence it rests on: the vote's
// revision, the entry's anchors and the current content hash of every path anchor. A
// verdict that does not decide promotion carries no fingerprint. It must run inside the
// vote's transaction, after the anchors exist, so the vote and the evidence it names
// are written together.
func stampApprovalEvidence(ctx context.Context, tx govstore.Tx, root, entryID string, rev int64, in *govstore.VoteInput) error {
	if in.Verdict != govstore.VerdictApprove {
		return nil
	}
	rv, err := tx.GetRevision(ctx, entryID, rev)
	if err != nil {
		return err
	}
	anchors, err := tx.ListAnchors(ctx, entryID)
	if err != nil {
		return err
	}
	manifest := evidenceManifest(root, rev, rv.ContentDigest, anchors)
	in.EvidenceManifest = manifest
	in.EvidenceFingerprint = govstore.Digest(manifest)
	return nil
}

// checkPromotionEvidence re-reads, inside the promoting transaction, the evidence the
// approvals counted toward this promotion rested on. A promotion proceeds only when a
// fresh quorum still matches the evidence as it is now: an approval whose fingerprint
// digests the same evidence, cast in this vote epoch on the served revision. A
// mismatch, or a vote without a fingerprint (a legacy approval, never silently treated
// as fresh), does not count toward that quorum. The returned drift is nil when the
// quorum holds; otherwise it names the current fingerprint, what changed and the
// approvals that no longer count, so the caller can refuse with re_propose.
func checkPromotionEvidence(ctx context.Context, tx govstore.Tx, root string, e govstore.Entry, ce ContextEntry,
	revisionAuthor string) (*EvidenceDrift, error) {
	votes, err := tx.ListVotes(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	anchors, err := tx.ListAnchors(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	current := evidenceManifest(root, e.Revision, e.ContentDigest, anchors)
	currentDigest := govstore.Digest(current)
	// The quorum is the one reconcileEntry promotes on: authors are excluded only in
	// multi-agent mode, and an open-mode assertion is its own single-approval basis.
	required := ce.RequiredVerifications
	excluded := map[string]bool{}
	if required > 1 {
		for _, who := range []string{ce.Source, revisionAuthor} {
			if key := strings.ToLower(strings.TrimSpace(who)); key != "" {
				excluded[key] = true
			}
		}
		if !ce.RequireVerification && IsOpenModeIdentity(ce.Source) && openModeAssertionStands(&ce) {
			required = 1
			excluded = map[string]bool{}
		}
	}
	drift := &EvidenceDrift{CurrentFingerprint: currentDigest}
	fresh := 0
	for _, v := range votes {
		if v.Verdict != govstore.VerdictApprove {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(v.Principal))
		if excluded[key] {
			continue
		}
		switch {
		case v.EvidenceFingerprint == "":
			drift.LegacyApprovals = unionInto(drift.LegacyApprovals, v.Principal)
		case v.EvidenceFingerprint != currentDigest:
			drift.Approvals = unionInto(drift.Approvals, v.Principal)
			if v.EvidenceManifest != "" {
				paths, anchorRefs := manifestDrift(v.EvidenceManifest, current)
				drift.Paths = unionInto(drift.Paths, paths...)
				drift.Anchors = unionInto(drift.Anchors, anchorRefs...)
			}
		default:
			fresh++
		}
	}
	if fresh >= max(required, 1) {
		return nil, nil
	}
	return drift, nil
}

// unionInto adds each of values to list that it does not already hold.
func unionInto(list []string, values ...string) []string {
	for _, v := range values {
		if !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}

// refusePromotion records a refused promotion: one re_propose event in the governance
// history naming the current fingerprint and what changed. The entry is not transitioned
// (it stays pending, or rejected, as it was), and its approvals are kept, because
// re-casting a stale one replaces it with a fresh fingerprint and the next settle can
// promote. The event carries hashes and names only, never file content, so nothing an
// unauthorized reader could not already see is disclosed.
func refusePromotion(ctx context.Context, tx govstore.Tx, workspaceID string, e govstore.Entry,
	actor govstore.Actor, drift *EvidenceDrift) error {
	_, err := tx.AppendEvent(ctx, govstore.EventInput{
		WorkspaceID: workspaceID, EntryID: e.ID, Type: govstore.EventRePropose, Revision: e.Revision,
		Note: "promotion refused: an approval's evidence changed; re-approve the served revision",
		Data: map[string]any{
			"outcome":              OutcomeRePropose,
			"evidence_fingerprint": drift.CurrentFingerprint,
			"paths":                drift.Paths,
			"anchors":              drift.Anchors,
			"approvals":            drift.Approvals,
			"legacy_approvals":     drift.LegacyApprovals,
		},
	}, actor)
	return err
}
