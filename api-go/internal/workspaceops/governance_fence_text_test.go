package workspaceops

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/govstore"
)

// WS-N6 round 3: a governance write goes through withMemoryStore, which maps a store
// error once, and governanceUpdate must not map it again. A double map rebuilt the
// message from err.Error() — Public plus ": " plus its own cause — so every 409 on the
// newly fenced paths carried its text doubled on the wire (respondError publishes
// de.Public). These pin the single mapping.
func TestGovernanceConflictTextIsNotDoubled(t *testing.T) {
	dir := t.TempDir()
	ws := "wsConflictText"
	// The author edits their own entry; an outsider would be refused as not the author.
	author := ContextActor{ID: "alice"}
	e, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "t", Content: "first", Permission: "readwrite"}}, author)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyContext(dir, ws, e.ID, "peer", true, ""); err != nil {
		t.Fatal(err)
	}
	// A base revision behind the head is the store's compare-and-set conflict. The head is
	// ahead of the served revision, so a second edit based on the old revision is refused.
	head := headRevision(t, dir, ws, e.ID)
	if head == 0 {
		t.Fatal("no head revision after verify")
	}
	_, err = EditContext(dir, ws, e.ID, EditRequest{BaseRevision: 1, Reason: "change", NewString: "second"}, author)
	if err != nil {
		t.Fatalf("first edit: %v", err)
	}
	_, err = EditContext(dir, ws, e.ID, EditRequest{BaseRevision: 1, Reason: "stale", NewString: "third"}, author)
	if !errors.Is(err, govstore.ErrConflict) {
		t.Fatalf("a stale edit was not a conflict: %v", err)
	}
	// The error EditContext returned went through one mapping. Read its raw cause: the
	// published text must be exactly what that cause maps to once, not a text built from
	// the already-mapped message.
	de, ok := AsDomainError(err)
	if !ok {
		t.Fatalf("EditContext's conflict was not classed: %v", err)
	}
	raw := errors.Unwrap(de)
	if raw == nil {
		raw = err
	}
	once := MapStoreError(raw)
	de2, ok := AsDomainError(once)
	if !ok || de2.Public != de.Public {
		t.Fatalf("the published 409 text differs from the single store mapping:\n got %q\nwant %q", de.Public, de2.Public)
	}
	if strings.Count(de.Public, "govstore: conflict") > 1 || strings.HasSuffix(de.Public, ": "+de.Public) {
		t.Fatalf("the conflict text is doubled: %q", de.Public)
	}
}

// MapStoreError is idempotent: mapping an already-mapped error returns it unchanged, so a
// second pass cannot rebuild (and thereby double) its text.
func TestMapStoreErrorIsIdempotent(t *testing.T) {
	cases := []error{
		&govstore.ConflictError{EntryID: "ctx_1", BaseRevision: 1, CurrentRevision: 2, CurrentDigest: "d", Reason: "stale"},
		&govstore.StaleFenceError{WorkspaceID: "ws", Presented: 1, Granted: 2},
		&govstore.FenceHolderError{WorkspaceID: "ws", Token: 2, Holder: "h:1", Host: "h", PID: 1, Reason: "holder alive"},
	}
	for _, err := range cases {
		once := MapStoreError(err)
		twice := MapStoreError(once)
		if twice != once {
			t.Fatalf("a second map changed the error: %v -> %v", once, twice)
		}
		if de, ok := AsDomainError(once); !ok || de.Public == "" {
			t.Fatalf("a store conflict did not map to a public domain error: %v", once)
		}
	}
}

// A held write lease is a 409 whose published text is the intended one, not a re-wrap of
// the store's message: the class and the public text are what a route answers with.
func TestFenceHeldMapsToConflictWithIntendedText(t *testing.T) {
	held := &govstore.FenceHolderError{WorkspaceID: "ws", Token: 3, Holder: "h:9", Host: "h", PID: 9,
		Reason: "holder on another host"}
	err := MapStoreError(errors.Join(held))
	de, ok := AsDomainError(err)
	if !ok || de.Class != ClassConflict {
		t.Fatalf("ErrFenceHeld class = %+v, want a conflict", de)
	}
	if !strings.Contains(de.Public, "governance write lease") || !strings.Contains(de.Public, "lease-clear") {
		t.Fatalf("ErrFenceHeld public text = %q", de.Public)
	}
	if strings.Contains(de.Public, "cannot take over write lease") {
		t.Fatalf("the public text leaked the store's internal message: %q", de.Public)
	}
}

// A stale-token refusal is a 409 with its own public text: StaleFenceError's message
// names the current holder ("host:pid") and the workspace, which stay on the cause and
// off the wire, as the ErrFenceHeld arm keeps its store text off.
func TestStaleFenceMapsToConflictWithIntendedText(t *testing.T) {
	stale := &govstore.StaleFenceError{WorkspaceID: "wsSecretName", Presented: 4, Granted: 5, Holder: "build-host-7:4242"}
	err := MapStoreError(stale)
	de, ok := AsDomainError(err)
	if !ok || de.Class != ClassConflict {
		t.Fatalf("StaleFenceError class = %+v, want a conflict", de)
	}
	if !strings.Contains(de.Public, "governance write lease") || !strings.Contains(de.Public, "taken over") {
		t.Fatalf("StaleFenceError public text = %q", de.Public)
	}
	for _, internal := range []string{"build-host-7", "4242", "wsSecretName", "govstore:", "token 4"} {
		if strings.Contains(de.Public, internal) {
			t.Fatalf("the public text leaked %q from the store's message: %q", internal, de.Public)
		}
	}
	if !errors.Is(err, govstore.ErrConflict) || !errors.As(err, new(*govstore.StaleFenceError)) {
		t.Fatalf("the mapped error lost its cause: %v", err)
	}
	if MapStoreError(err) != err {
		t.Fatal("mapping the mapped stale refusal again changed it")
	}
}

// A write queued behind this process's own earlier writer on the workspace (the
// in-process gate) waits at most governanceWriteWait and then gets the lease wait's 409
// class, not an unbounded wait; a caller that cancels stops waiting at once. Neither
// runs the write.
func TestGovernanceGateWaitIsBoundedAndCancellable(t *testing.T) {
	dir := t.TempDir()
	ws := "wsGateWait"
	saved := governanceWriteWait
	governanceWriteWait = 50 * time.Millisecond
	t.Cleanup(func() { governanceWriteWait = saved })
	path, err := filepath.Abs(memoryStorePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	// A stuck in-process writer holds the gate for the whole test.
	gate, release := acquireGovernanceGate(path + "\x00" + ws)
	gate.ch <- struct{}{}
	t.Cleanup(func() { <-gate.ch; release() })
	ran := func(govstore.Tx) error { t.Error("the queued write ran while the gate was held"); return nil }

	start := time.Now()
	err = governanceUpdate(context.Background(), dir, ws, ran)
	if waited := time.Since(start); waited > 30*time.Second {
		t.Fatalf("the gate wait took %s, want about governanceWriteWait", waited)
	}
	de, ok := AsDomainError(err)
	if !ok || de.Class != ClassConflict || !errors.Is(err, govstore.ErrFenceHeld) {
		t.Fatalf("gate timeout = %v, want a 409 conflict classed ErrFenceHeld", err)
	}
	if !strings.Contains(de.Public, "in progress in this process") || strings.Contains(de.Public, "lease-clear") {
		t.Fatalf("gate timeout public text = %q", de.Public)
	}
	var held *govstore.FenceHolderError
	if !errors.As(err, &held) || held.Reason != "waited for the holder" {
		t.Fatalf("gate timeout cause = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = governanceUpdate(ctx, dir, ws, ran)
	if !errors.As(err, &held) || held.Reason != "caller cancelled" || !errors.Is(err, govstore.ErrFenceHeld) {
		t.Fatalf("a cancelled gate wait = %v, want the 409 class with reason caller cancelled", err)
	}
}

// ProposeContextWithContext passes the caller's context to the lease wait: a caller that
// has gone away does not keep a proposal queued behind another writer.
func TestProposeContextStopsWaitingWhenTheCallerCancels(t *testing.T) {
	dir := t.TempDir()
	ws := "wsProposeCtx"
	path, err := filepath.Abs(memoryStorePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	gate, release := acquireGovernanceGate(path + "\x00" + ws)
	gate.ch <- struct{}{}
	t.Cleanup(func() { <-gate.ch; release() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, err = ProposeContextWithContext(ctx, dir, ws, ProposeContextRequest{Title: "t", Content: "a fact", Source: "alice"})
	if !errors.Is(err, govstore.ErrFenceHeld) {
		t.Fatalf("a cancelled proposal = %v, want the gate's 409", err)
	}
	if waited := time.Since(start); waited > 10*time.Second {
		t.Fatalf("a cancelled proposal waited %s", waited)
	}
}
