package workspaceops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// WS-N21: an approval binds to the evidence it rested on, and a promotion re-reads
// that evidence in the same transaction.

// evidencePromoted proposes one memory anchored to path in a two-principal workspace.
func evidenceProposal(t *testing.T, dir, ws, root, author, path, content string) *ContextEntry {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, path), []byte("package x\n\nconst Port = 8081\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "the port", Content: content, Permission: "readwrite", Paths: []string{path},
	}}, ContextActor{ID: author})
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if e.Promoted {
		t.Fatalf("a two-principal proposal is promoted before its peers approve: %+v", e)
	}
	return e
}

// reProposeEvents reads the refusals recorded for one entry, oldest first.
func reProposeEvents(t *testing.T, dir, ws, entryID string) []govstore.Event {
	t.Helper()
	var out []govstore.Event
	err := memoryView(context.Background(), dir, ws, func(r govstore.Reader) error {
		var err error
		out, err = r.ListEvents(context.Background(), govstore.EventFilter{WorkspaceID: ws, EntryID: entryID,
			Types: []string{govstore.EventRePropose}})
		return err
	})
	if err != nil {
		t.Fatalf("read re_propose events: %v", err)
	}
	return out
}

// The acceptance case: the file an approval rested on changes before the promotion, so
// the promotion is refused with re_propose (one event naming the drift) and the entry
// stays pending; re-casting the stale approval then promotes it.
func TestPromotionRefusedWhenEvidenceChangedBetweenApprovals(t *testing.T) {
	dataDir, ws, root, _ := reviewRepo(t)
	e := evidenceProposal(t, dataDir, ws, root, "author", "srv.go", "the server listens on 8081")
	if _, err := VerifyContext(dataDir, ws, e.ID, "peer-1", true, ""); err != nil {
		t.Fatalf("first approval: %v", err)
	}
	// The evidence the first approval read moves.
	if err := os.WriteFile(filepath.Join(root, "srv.go"), []byte("package x\n\nconst Port = 9000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := VerifyContext(dataDir, ws, e.ID, "peer-2", true, "")
	if err != nil {
		t.Fatalf("second approval: %v", err)
	}
	if out.RePropose == nil {
		t.Fatalf("a promotion over changed evidence was not refused: %+v", out)
	}
	if out.Promoted || out.VerificationMode != "" {
		t.Fatalf("the refused promotion still promoted: %+v", out)
	}
	if got, _ := entryView(t, dataDir, ws, e.ID, false); got.Promoted || got.Status != govstore.StatusPending {
		t.Fatalf("the store promoted the refused entry: %+v", got)
	}
	events := reProposeEvents(t, dataDir, ws, e.ID)
	if len(events) != 1 {
		t.Fatalf("want exactly one re_propose event, got %d", len(events))
	}
	var data struct {
		Outcome             string   `json:"outcome"`
		EvidenceFingerprint string   `json:"evidence_fingerprint"`
		Paths               []string `json:"paths"`
		Approvals           []string `json:"approvals"`
	}
	if err := json.Unmarshal(events[0].Data, &data); err != nil {
		t.Fatalf("re_propose data: %v (%s)", err, events[0].Data)
	}
	if data.Outcome != OutcomeRePropose || data.EvidenceFingerprint == "" {
		t.Fatalf("re_propose event lacks the outcome or the current fingerprint: %s", events[0].Data)
	}
	if len(data.Paths) != 1 || data.Paths[0] != "srv.go" || len(data.Approvals) != 1 || data.Approvals[0] != "peer-1" {
		t.Fatalf("re_propose event names the wrong drift: %s", events[0].Data)
	}
	// Re-casting the stale approval replaces it with a fresh fingerprint, and the next
	// settle promotes the entry: nothing was lost but the convinction.
	out, err = VerifyContext(dataDir, ws, e.ID, "peer-1", true, "")
	if err != nil {
		t.Fatalf("re-approval: %v", err)
	}
	if !out.Promoted || out.VerificationMode != VerificationPeer || out.RePropose != nil {
		t.Fatalf("re-cast approvals did not promote: %+v", out)
	}
}

// Unchanged evidence promotes exactly as before the fingerprint existed.
func TestUnchangedEvidencePromotesAsBefore(t *testing.T) {
	dataDir, ws, root, _ := reviewRepo(t)
	e := evidenceProposal(t, dataDir, ws, root, "author", "srv.go", "the server listens on 8081")
	if _, err := VerifyContext(dataDir, ws, e.ID, "peer-1", true, ""); err != nil {
		t.Fatal(err)
	}
	out, err := VerifyContext(dataDir, ws, e.ID, "peer-2", true, "")
	if err != nil {
		t.Fatalf("second approval: %v", err)
	}
	if !out.Promoted || out.VerificationMode != VerificationPeer || out.RePropose != nil {
		t.Fatalf("unchanged evidence did not promote as before: %+v", out)
	}
	if events := reProposeEvents(t, dataDir, ws, e.ID); len(events) != 0 {
		t.Fatalf("an unchanged set recorded a refusal: %d", len(events))
	}
	if len(out.PathHashes) == 0 {
		t.Fatalf("the promotion captured no drift baseline: %+v", out)
	}
}

// A verdict cast before fingerprints existed is never silently treated as fresh: a
// promotion resting on it is refused and names it as the legacy approval to re-cast.
func TestLegacyApprovalIsNeverTreatedAsFresh(t *testing.T) {
	dataDir, ws, root, _ := reviewRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var refusal *EvidenceDrift
	err := memoryUpdate(ctx, dataDir, ws, func(tx govstore.Tx) error {
		e, err := tx.InsertEntry(ctx, govstore.NewEntry{ID: "ctx_legacy00001", WorkspaceID: ws, Title: "t",
			Content: "the entry predates fingerprints", Permission: "readwrite", Paths: []string{"a.go"},
			RequiredVerifications: 2}, govstore.Actor{Principal: "author"})
		if err != nil {
			return err
		}
		// Votes recorded without the stamping path stand for a verdict cast by an older
		// build: the fingerprint columns keep their empty default.
		for _, who := range []string{"peer-1", "peer-2"} {
			if _, err := tx.RecordVote(ctx, govstore.VoteInput{EntryID: e.ID, Verdict: govstore.VerdictApprove},
				govstore.Actor{Principal: who}); err != nil {
				return err
			}
		}
		out, _, err := settleEntry(ctx, tx, ws, e.ID, 2, root, govstore.Actor{Principal: "peer-2"})
		refusal = out.RePropose
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if refusal == nil {
		t.Fatal("a promotion resting on legacy approvals was allowed")
	}
	if len(refusal.LegacyApprovals) != 2 || len(refusal.Approvals) != 0 {
		t.Fatalf("legacy approvals not named: %+v", refusal)
	}
	if got, _ := entryView(t, dataDir, ws, "ctx_legacy00001", false); got.Promoted {
		t.Fatalf("the store promoted over legacy approvals: %+v", got)
	}
	events := reProposeEvents(t, dataDir, ws, "ctx_legacy00001")
	if len(events) != 1 || !jsonHasLegacy(t, events[0].Data) {
		t.Fatalf("the legacy refusal is not recorded once with its approvals: %d %s", len(events), events[0].Data)
	}
}

func jsonHasLegacy(t *testing.T, raw json.RawMessage) bool {
	t.Helper()
	var data struct {
		Legacy []string `json:"legacy_approvals"`
	}
	return json.Unmarshal(raw, &data) == nil && len(data.Legacy) == 2
}

// A peer sees the refusal and the approvals to re-cast, never the author's evidence
// set: the paths and anchors that moved stay in the entry's history, which the author
// and a verifier read, not in a peer's verify result.
func TestRefusalWithholdsEvidenceFromPeers(t *testing.T) {
	dataDir, ws, root, _ := reviewRepo(t)
	e := evidenceProposal(t, dataDir, ws, root, "author", "srv.go", "the server listens on 8081")
	if _, err := VerifyContext(dataDir, ws, e.ID, "peer-1", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "srv.go"), []byte("package x\n\nconst Port = 9000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	peer, err := VerifyContext(dataDir, ws, e.ID, "peer-2", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if peer.RePropose == nil {
		t.Fatalf("no refusal: %+v", peer)
	}
	if len(peer.RePropose.Paths) != 0 || len(peer.RePropose.Anchors) != 0 {
		t.Fatalf("a peer's refusal disclosed the evidence set: %+v", peer.RePropose)
	}
	if len(peer.RePropose.Approvals) != 1 || peer.RePropose.Approvals[0] != "peer-1" || peer.RePropose.CurrentFingerprint == "" {
		t.Fatalf("a peer's refusal lost the approvals or the fingerprint: %+v", peer.RePropose)
	}
	// The evidence set is in the entry's history, which the refusal wrote once.
	events := reProposeEvents(t, dataDir, ws, e.ID)
	if len(events) != 1 || !jsonHasPath(t, events[0].Data, "srv.go") {
		t.Fatalf("the refusal's history does not name the changed path: %d", len(events))
	}
}

func jsonHasPath(t *testing.T, raw json.RawMessage, path string) bool {
	t.Helper()
	var data struct {
		Paths []string `json:"paths"`
	}
	return json.Unmarshal(raw, &data) == nil && len(data.Paths) == 1 && data.Paths[0] == path
}

// A writer that changes the evidence and a promotion settle serialize: the outcome is
// either a promotion with no refusal, or a refusal with no promotion, never a torn
// state, and every approval is kept either way.
func TestConcurrentEvidenceWriterSerializesWithPromotion(t *testing.T) {
	dataDir, ws, root, _ := reviewRepo(t)
	e := evidenceProposal(t, dataDir, ws, root, "author", "srv.go", "the server listens on 8081")
	if _, err := VerifyContext(dataDir, ws, e.ID, "peer-1", true, ""); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	approveErr := make(chan error, 1)
	writerErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		_, err := VerifyContext(dataDir, ws, e.ID, "peer-2", true, "")
		approveErr <- err
	}()
	go func() {
		defer wg.Done()
		// A writer that changes the entry's anchor set while the promotion settles.
		writerErr <- memoryUpdate(context.Background(), dataDir, ws, func(tx govstore.Tx) error {
			return tx.ReplaceAnchors(context.Background(), e.ID, []string{"srv.go", "app.go"}, nil,
				govstore.Actor{Principal: "reanchor-bot"})
		})
	}()
	wg.Wait()
	if err := <-approveErr; err != nil {
		t.Fatalf("approval: %v", err)
	}
	if err := <-writerErr; err != nil {
		t.Fatalf("concurrent writer: %v", err)
	}
	got, _ := entryView(t, dataDir, ws, e.ID, false)
	refusals := reProposeEvents(t, dataDir, ws, e.ID)
	switch {
	case got.Promoted && len(refusals) != 0:
		t.Fatalf("promoted with a recorded refusal: %+v (%d refusals)", got, len(refusals))
	case !got.Promoted && len(refusals) == 0:
		t.Fatalf("neither promoted nor refused: %+v", got)
	}
	votes := servedVotes(t, dataDir, ws, e.ID)
	if len(votes) != 2 {
		t.Fatalf("a concurrent writer lost an approval: %d votes", len(votes))
	}
}

// servedVotes reads the counting verdicts on an entry's served revision.
func servedVotes(t *testing.T, dir, ws, entryID string) []govstore.Vote {
	t.Helper()
	var out []govstore.Vote
	if err := memoryView(context.Background(), dir, ws, func(r govstore.Reader) error {
		var err error
		out, err = r.ListVotes(context.Background(), entryID, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
