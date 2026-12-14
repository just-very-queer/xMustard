package workspaceops

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// A governance write takes a lease, commits under its token, and releases it. The lease
// is routine state, so it is not audited; the event data does not change either (the
// token is not put on the wire on the default path).
func TestGovernanceWriteTakesAndReleasesItsLease(t *testing.T) {
	dir := t.TempDir()
	ws := "wsFence"
	if _, err := ProposeContext(dir, ws, ProposeContextRequest{Title: "t", Content: "first", Permission: "readwrite"}); err != nil {
		t.Fatal(err)
	}
	s, release, err := acquireMemoryStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := s.View(context.Background(), func(r govstore.Reader) error {
		evs, err := r.ListEvents(context.Background(), govstore.EventFilter{WorkspaceID: ws})
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if strings.Contains(string(ev.Data), "fence_token") {
				return errors.New("the default path put fence_token on an event")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// the lease was released: the row is free and the token advanced past the first grant
	if err := s.CheckWriteFence(context.Background(), govstore.Fence{WorkspaceID: ws, Token: 1,
		Holder: govstore.CurrentProcessFence().HolderName()}); !errors.Is(err, govstore.ErrConflict) {
		t.Fatalf("a released lease checked clean: %v", err)
	}
}

// Every governance write takes and releases its own token, so two sequential writes get
// distinct tokens and no lease leaks between them.
func TestSequentialGovernanceWritesTakeFreshTokens(t *testing.T) {
	dir := t.TempDir()
	ws := "wsSeq"
	first := proposer(t, dir, ws, "alice", "one")
	second := proposer(t, dir, ws, "bob", "two")
	if first == second {
		t.Fatalf("two writes shared lease state: %s", first)
	}
}

// Parallel governance writes on one process are serialized by the in-process gate, so
// every propose commits and no lease deadlocks the others.
func TestParallelGovernanceWritesAllCommit(t *testing.T) {
	dir := t.TempDir()
	ws := "wsParallel"
	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
				Title: "t", Content: "parallel " + string(rune('a'+i)), Permission: "readwrite"}},
				ContextActor{ID: "writer" + string(rune('a'+i))})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel propose: %v", err)
		}
	}
	all, err := ListContextEntries(dir, ws, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != n {
		t.Fatalf("entries = %d, want %d", len(all), n)
	}
}

// proposer proposes an entry and returns the workspace's lease token after the write, so
// two sequential proposals can be compared for a fresh token each time.
func proposer(t *testing.T, dir, ws, who, content string) string {
	t.Helper()
	if _, err := Remember(dir, ws, RememberRequest{ProposeContextRequest: ProposeContextRequest{
		Title: "t", Content: content, Permission: "readwrite"}}, ContextActor{ID: who}); err != nil {
		t.Fatalf("remember %q: %v", content, err)
	}
	return leaseToken(t, dir, ws)
}

// leaseToken reads the workspace's current lease token from the store.
func leaseToken(t *testing.T, dir, ws string) string {
	t.Helper()
	s, release, err := acquireMemoryStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	lease, err := s.WriteLease(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	return strconv.FormatInt(lease.Token, 10)
}
