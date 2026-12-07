package workspaceops

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// openCountingMemoryStore turns on the store's statement counter and clears the open
// stores, so the next call opens a store that counts. It returns the counter and undoes
// both when the test ends.
func openCountingMemoryStore(t *testing.T) *atomic.Int64 {
	t.Helper()
	counter := &atomic.Int64{}
	memoryStoreOptions = func(string) govstore.Options { return govstore.Options{StatementCounter: counter} }
	CloseMemoryStores()
	t.Cleanup(func() {
		memoryStoreOptions = nil
		CloseMemoryStores()
	})
	return counter
}

// queueFixture inserts n pending proposals of distinct authors in one transaction, so a
// large fixture does not pay a durable commit per row. Every author is distinct, so none
// is bob's, and each row reaches the guard and the listing.
func queueFixture(t *testing.T, dir, ws string, n int) {
	t.Helper()
	ctx := context.Background()
	if err := memoryUpdate(ctx, dir, ws, func(tx govstore.Tx) error {
		for i := 0; i < n; i++ {
			author := "author-" + strconv.Itoa(i)
			_, err := tx.InsertEntry(ctx, govstore.NewEntry{
				ID: fmt.Sprintf("ctx_count_%05d", i), WorkspaceID: ws, Title: "t" + strconv.Itoa(i),
				Content: "the build uses make " + strconv.Itoa(i), Permission: "readwrite", RequiredVerifications: 2,
			}, govstore.Actor{Principal: author, Owner: author})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert %d pending entries: %v", n, err)
	}
}

// TestTheApprovalQueueCostsABoundedNumberOfQueries is the row's cost assertion, read on
// the operation rather than inferred from a bench figure: awaiting_me's query count must
// not grow with the queue. The queue is grown by four pages of storeListPage and the
// count must not scale with the rows: a per-row path pays about two statements per row,
// and the batched listing pays a fixed handful per page, which is what "a listing costs a
// bounded number of queries rather than a number that grows with the queue" means
// (WS-FIX-22b Goal and Acceptance).
//
// The comparison is small against large, not the large absolute count. Some reads scale
// with pages by design (one ListEntries per page; one RevisionOwners, editEventOwners,
// PendingOwnerVoices, RevisionHeaders and PendingVotes per page, the first three split
// into 200-key chunks), and a queue is complete by contract, so the number of pages is
// whatever the queue has. What must not happen is a per-row read, and that is what the
// ratio pins: four more pages of rows may multiply the page-level statements, but they
// must not multiply the cost by the row count.
func TestTheApprovalQueueCostsABoundedNumberOfQueries(t *testing.T) {
	dir, ws := ownerPolicyDir(t, DistinctOwner), "ws"
	h := humanApprover("bob", "bob")
	queueFixture(t, dir, ws, 100)
	counter := openCountingMemoryStore(t)
	before := counter.Load()
	small, err := HumanApprovalQueue(dir, ws, h, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	smallCount := counter.Load() - before

	// four more pages of rows. The delta is taken around the queue call alone, so the
	// fixture's writes, which are per-row by contract, are not counted as the queue's cost.
	queueFixture2(t, dir, ws, storeListPage*4)
	before = counter.Load()
	large, err := HumanApprovalQueue(dir, ws, h, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	largeCount := counter.Load() - before

	if small.Total != 100 || large.Total != 100+storeListPage*4 {
		t.Fatalf("the queue listed %d and %d rows, want 100 and %d: the fixture did not "+
			"reach the queue", small.Total, large.Total, 100+storeListPage*4)
	}
	// A per-row path would run at least one statement per row, so growing by
	// storeListPage*4 = 2,000 rows would add 2,000 statements. The batched listing's
	// growth is a fixed handful per page (the page's ListEntries plus its three
	// 500-row batches, its two whole-page batches and its 200-key chunks), so four more
	// pages add a small multiple of the first page's cost and never a per-row one.
	const perRowWouldBe = storeListPage * 4
	if grew := largeCount - smallCount; grew >= perRowWouldBe/4 {
		t.Fatalf("awaiting_me grew from %d to %d statements when four pages of rows were "+
			"added (%d more), which is on the per-row scale: the listing still costs a "+
			"query per row", smallCount, largeCount, grew)
	}
	// The absolute ceiling keeps a change that fanned each page out into many statements
	// from passing the ratio check quietly. A page of 500 rows costs at most this many
	// statements by the batches above; the bound is per page so it tracks storeListPage.
	perPage := largeCount / ((100 + storeListPage*4 + storeListPage - 1) / storeListPage)
	if perPage > 40 {
		t.Fatalf("awaiting_me over %d rows ran %d statements, about %d per page: the "+
			"batched listing's fixed cost per page is above the 40-statement bound",
			large.Total, largeCount, perPage)
	}
	if counter.Load() <= 0 {
		t.Fatalf("the counter read no statements, so the store was opened without it and " +
			"this test asserted nothing")
	}
}

// queueFixture2 inserts ids distinct from queueFixture's, so a queue can be grown past a
// page without reusing an id.
func queueFixture2(t *testing.T, dir, ws string, n int) {
	t.Helper()
	ctx := context.Background()
	if err := memoryUpdate(ctx, dir, ws, func(tx govstore.Tx) error {
		for i := 0; i < n; i++ {
			author := "grow-author-" + strconv.Itoa(i)
			_, err := tx.InsertEntry(ctx, govstore.NewEntry{
				ID: fmt.Sprintf("ctx_grow_%05d", i), WorkspaceID: ws, Title: "t" + strconv.Itoa(i),
				Content: "tests need docker " + strconv.Itoa(i), Permission: "readwrite", RequiredVerifications: 2,
			}, govstore.Actor{Principal: author, Owner: author})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert %d more pending entries: %v", n, err)
	}
}
