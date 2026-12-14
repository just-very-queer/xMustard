package govstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testHolder is a FenceHolder pinned to a fake process, so a test chooses per case
// whether that process is alive, gone, or unknowable, without depending on the real
// process table.
func testHolder(host string, pid int, start int64, gone func(int, int64) (bool, bool)) FenceHolder {
	return FenceHolder{PID: pid, Host: host, StartMarker: start, ProvenGone: gone}
}

// probe builds an asker's knowledge of recorded holders: the pids in dead are gone, the
// pids in unknowable are unknowable, and every other pid is alive. It is a closure over
// pid because a real ProvenGone asks the platform about the pid the lease names.
func probe(dead, unknowable map[int]bool) func(int, int64) (bool, bool) {
	return func(pid int, _ int64) (bool, bool) {
		switch {
		case dead[pid]:
			return true, true
		case unknowable[pid]:
			return false, false
		default:
			return false, true
		}
	}
}

var (
	// alive: every recorded holder is alive
	alive = probe(map[int]bool{}, nil)
	// reaped: every recorded holder is gone
	reaped = probe(map[int]bool{111: true, 501: true, 601: true, 901: true}, nil)
	// unknown: every recorded holder is unknowable
	unknown = probe(nil, map[int]bool{333: true})
)

// A free workspace grants its first token and a live holder's lease is not taken over.
// The first grant is routine state, not an audited decision, but the refusal is audited.
func TestAcquireFenceGrantsOnceAndRefusesALiveHolder(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	f, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 101, 9001, alive))
	if err != nil || f.Token != 1 || f.WorkspaceID != "ws1" {
		t.Fatalf("first grant = %+v, %v", f, err)
	}
	if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 202, 9002, alive)); !errors.Is(err, ErrFenceHeld) {
		t.Fatalf("second acquire while live = %v, want ErrFenceHeld", err)
	}
	audit, err := s.WriteFenceAudit(ctx, "ws1", 0, 100)
	if err != nil || len(audit) != 1 || audit[0].Outcome != FenceRefused {
		t.Fatalf("audit = %+v, %v (a routine grant is not a decision)", audit, err)
	}
	// The refusal names who was refused (an acquisition presents no token) and the lease
	// it was refused against.
	if r := audit[0]; r.Holder != "host-a:202" || r.Token != 0 || r.PID != 202 || r.Host != "host-a" ||
		r.PriorHolder != f.Holder || r.PriorToken != f.Token || r.Detail != "holder alive" {
		t.Fatalf("refusal row = %+v, want asker host-a:202 against %s/%d", r, f.Holder, f.Token)
	}
}

// A lease whose holder is proven gone is reclaimed with the next token, and the dead
// holder's own late write is refused and audited.
func TestDeadWriterLeaseIsReclaimedAndItsLateWriteRefused(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	dead, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 111, 9001, reaped))
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 222, 9002, probe(map[int]bool{111: true}, nil)))
	if err != nil || live.Token != dead.Token+1 {
		t.Fatalf("reclaim = %+v, %v", live, err)
	}
	err = s.WithWriteFence(ctx, dead, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "late", WorkspaceID: "ws1", Content: "late write"}, alice)
		return e
	})
	var stale *StaleFenceError
	if !errors.As(err, &stale) || stale.Presented != dead.Token || stale.Granted != live.Token {
		t.Fatalf("late write = %v, want *StaleFenceError %d->%d", err, dead.Token, live.Token)
	}
	if _, err := s.GetEntry(ctx, "late"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused late write committed: %v", err)
	}
	audit, _ := s.WriteFenceAudit(ctx, "ws1", 0, 100)
	var refused []FenceAudit
	for _, a := range audit {
		if a.Outcome == FenceRefused {
			refused = append(refused, a)
		}
	}
	if len(refused) != 1 || !strings.Contains(refused[0].Detail, "stale token") {
		t.Fatalf("refusal audit = %+v", refused)
	}
	// The row names the refused writer and the token it presented, against the lease that
	// refused it: not the current holder twice.
	r := refused[0]
	if r.Holder != dead.Holder || r.Token != dead.Token || r.PID != 111 || r.Host != "host-a" ||
		r.PriorHolder != live.Holder || r.PriorToken != live.Token {
		t.Fatalf("stale refusal row = %+v, want asker %s/%d against %s/%d", r, dead.Holder, dead.Token, live.Holder, live.Token)
	}
}

// A holder whose liveness cannot be read is never reclaimed, so a lease is not stolen on
// a guess. A holder that recorded no start marker is still probed by pid: a live pid
// reads as "holder alive" (waited for, never stolen) rather than "start unknown", so a
// platform that cannot report a marker does not make its own lease unservable.
func TestNoFalseReclaim(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	// This process's pid is certainly alive, and its start marker is deliberately not
	// recorded: the probe must still read it as alive rather than refusing on a missing
	// marker. (A re-entrant take by the same holder is a no-op, so the asker is a
	// different pid on the same installation.)
	me := os.Getpid()
	if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", me, 0, alive)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		holder FenceHolder
		reason string
	}{
		{"other host", testHolder("host-b", 222, 9002, probe(nil, nil)), "holder on another host"},
		// The hook cannot tell about the recorded pid (this test's own, alive), so the
		// platform probe answers, and its "alive" wins even though no start marker was
		// recorded.
		{"alive without a marker", testHolder("host-a", 999, 1, probe(nil, map[int]bool{me: true})), "holder alive"},
	}
	for _, c := range cases {
		f, err := s.AcquireWriteFence(ctx, "ws1", c.holder)
		var held *FenceHolderError
		if !errors.Is(err, ErrFenceHeld) || !errors.As(err, &held) || held.Reason != c.reason || f.Token != 0 {
			t.Fatalf("%s: acquire = %+v, %v (want %q)", c.name, f, err, c.reason)
		}
	}
	var token int64
	var holder string
	if err := s.readers.QueryRow("SELECT token, holder FROM write_leases WHERE workspace_id = 'ws1'").Scan(&token, &holder); err != nil {
		t.Fatal(err)
	}
	if token != 1 || !strings.Contains(holder, fmt.Sprintf(":%d", me)) {
		t.Fatalf("lease after refusals = token %d holder %q", token, holder)
	}
}

// A wait that ends because its deadline expires is the same audited "waited for the
// holder" 409, not a bare context error reaching HTTP as a 500. A wait the caller
// cancelled (a disconnected client, an MCP cancellation) is answered with the same 409
// class but is not a lease decision, so it leaves no row in the append-only audit.
func TestWaitedOutAcquireIsA409NotAContextError(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	// A live holder on this installation, so the acquirer waits (never displaces it).
	live, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", os.Getpid(), 0, alive))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"deadline", "cancel"} {
		before := countRows(t, s, "SELECT count(*) FROM write_fence_audit")
		var wctx context.Context
		var cancel context.CancelFunc
		if name == "deadline" {
			wctx, cancel = context.WithTimeout(ctx, 15*time.Millisecond)
		} else {
			wctx, cancel = context.WithCancel(ctx)
			go func() { time.Sleep(15 * time.Millisecond); cancel() }()
		}
		_, err := s.AcquireWriteFenceBlocking(wctx, "ws1", testHolder("host-a", 999, 1, alive))
		cancel()
		want := map[string]string{"deadline": "waited for the holder", "cancel": "caller cancelled"}[name]
		var held *FenceHolderError
		if !errors.As(err, &held) || held.Reason != want {
			t.Fatalf("%s: acquire = %v, want a FenceHolderError %q", name, err, want)
		}
		if !errors.Is(err, ErrFenceHeld) {
			t.Fatalf("%s: a waited-out acquire did not classify as ErrFenceHeld: %v", name, err)
		}
		audit, _ := s.WriteFenceAudit(ctx, "ws1", int64(before), 200)
		switch name {
		case "deadline":
			if len(audit) != 1 || audit[0].Outcome != FenceRefused || audit[0].Detail != "waited for the holder" ||
				audit[0].Holder != "host-a:999" || audit[0].PriorHolder != live.Holder {
				t.Fatalf("deadline: audit = %+v, want one refusal of host-a:999 against %s", audit, live.Holder)
			}
		case "cancel":
			if len(audit) != 0 {
				t.Fatalf("cancel: a caller's cancellation was audited as a lease decision: %+v", audit)
			}
		}
	}
}

// A holder on the same installation is still recognisable after a hostname change: a
// lease recorded under one name but the same machine id is never answered "another
// host", so it stays reclaimable and a live holder is still waited for. A row from
// before the machine identity existed falls back to the hostname.
func TestHostnameChangeDoesNotHideTheHolder(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	// Recorded on host-a of machine M; the asker is on renamed-host of the same machine M.
	held := FenceHolder{PID: 111, Host: "host-a", Machine: "M", StartMarker: 1, ProvenGone: unknown}
	if _, err := s.AcquireWriteFence(ctx, "ws1", held); err != nil {
		t.Fatal(err)
	}
	asker := FenceHolder{PID: 222, Host: "renamed-host", Machine: "M", StartMarker: 2,
		ProvenGone: probe(nil, map[int]bool{111: true})}
	// The hook cannot tell, so the platform probe decides; pid 111 is almost certainly gone
	// on Linux, yielding a reclaim rather than a refusal. Either answer proves the identity
	// matched: a hostname mismatch would be "holder on another host".
	f, err := s.AcquireWriteFence(ctx, "ws1", asker)
	var holderErr *FenceHolderError
	switch {
	case err == nil:
		if f.Token != 2 {
			t.Fatalf("reclaim under a renamed host = %+v, want token 2", f)
		}
	case errors.As(err, &holderErr):
		if holderErr.Reason == "holder on another host" {
			t.Fatalf("a renamed host was read as another installation: %v", err)
		}
	default:
		t.Fatalf("unexpected error: %v", err)
	}

	// A different machine id is another installation, whatever the hostname.
	s2 := openTestStore(t, nil)
	if _, err := s2.AcquireWriteFence(ctx, "ws1", FenceHolder{PID: 333, Host: "same", Machine: "M2", StartMarker: 1,
		ProvenGone: alive}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.AcquireWriteFence(ctx, "ws1", FenceHolder{PID: 334, Host: "same", Machine: "M3", StartMarker: 2,
		ProvenGone: alive}); !errors.Is(err, ErrFenceHeld) {
		t.Fatalf("another installation's holder was displaced: %v", err)
	}

	// A row written with no machine id is compared by host, as before.
	s3 := openTestStore(t, nil)
	if _, err := s3.AcquireWriteFence(ctx, "ws1", FenceHolder{PID: 335, Host: "h", StartMarker: 1, ProvenGone: alive}); err != nil {
		t.Fatal(err)
	}
	var other *FenceHolderError
	if _, err := s3.AcquireWriteFence(ctx, "ws1", FenceHolder{PID: 336, Host: "other", Machine: "M", StartMarker: 2,
		ProvenGone: alive}); !errors.As(err, &other) || other.Reason != "holder on another host" {
		t.Fatalf("a no-machine row did not fall back to the hostname: %v", err)
	}
}

// Two containers sharing one data volume and one machine id number their pids in
// different pid namespaces, so a holder recorded in another namespace is another
// installation: it is refused, never taken over, even when the asker's own probe would
// call its pid gone. A namespaced holder is never matched by hostname either. Inside one
// namespace a gone holder is still reclaimed.
func TestHolderInAnotherPidNamespaceIsNeverTakenOver(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	inA := FenceHolder{PID: 42, Host: "pod", Machine: "mid/pid:[4026532001]", StartMarker: 7, ProvenGone: alive}
	held, err := s.AcquireWriteFence(ctx, "ws1", inA)
	if err != nil {
		t.Fatal(err)
	}
	everyPidGone := func(int, int64) (bool, bool) { return true, true }
	askers := map[string]FenceHolder{
		"another namespace, same machine id": {PID: 43, Host: "pod", Machine: "mid/pid:[4026532002]", StartMarker: 8,
			ProvenGone: everyPidGone},
		"the initial namespace, same hostname, no machine id": {PID: 44, Host: "pod", StartMarker: 9,
			ProvenGone: everyPidGone},
	}
	for name, asker := range askers {
		_, err := s.AcquireWriteFence(ctx, "ws1", asker)
		var refused *FenceHolderError
		if !errors.As(err, &refused) || refused.Reason != "holder on another host" {
			t.Fatalf("%s: acquire = %v, want a refusal as another host", name, err)
		}
	}
	if info, _ := s.WriteLease(ctx, "ws1"); info.Token != held.Token || info.Holder != held.Holder {
		t.Fatalf("the live holder's lease moved: %+v, want %+v", info, held)
	}
	// The same namespace still reclaims a holder proven gone.
	sameNS := FenceHolder{PID: 45, Host: "pod", Machine: inA.Machine, StartMarker: 10, ProvenGone: everyPidGone}
	next, err := s.AcquireWriteFence(ctx, "ws1", sameNS)
	if err != nil || next.Token != held.Token+1 {
		t.Fatalf("reclaim inside one namespace = %+v, %v", next, err)
	}
}

// A holder that recorded no start marker and whose pid is proven gone is reclaimed: a
// missing marker no longer makes a dead lease unreclaimable, only an alive-or-unknown one.
func TestGoneHolderWithoutStartMarkerIsReclaimed(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	dead, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 4711, 0, probe(map[int]bool{4711: true}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// The hook proves it gone; a later holder records no marker of its own either.
	next, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 4712, 0, probe(map[int]bool{4711: true}, nil)))
	if err != nil || next.Token != dead.Token+1 {
		t.Fatalf("reclaim without a start marker = %+v, %v (want token %d)", next, err, dead.Token+1)
	}
	// The dead holder's late write is refused, as for any reclaimed lease.
	if err := s.WithWriteFence(ctx, dead, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "late-0", WorkspaceID: "ws1", Content: "x"}, alice)
		return e
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a late write under a reclaimed marker-0 lease was accepted: %v", err)
	}
}

// Two writers race to promote and supersede the same entry at the same instant, each
// asking for the workspace lease with a live process identity. Exactly one acquires; the
// other is refused with ErrFenceHeld, so the shared entry has one fenced winner, and the
// loser's waited-out refusal is the one audit row the race leaves (the winner took a free
// lease, no contested wait, so no `granted` row: that row is
// TestContestedGrantAfterAMaterialWaitIsAudited's, at or past fenceGrantAuditWait). The
// loser's later write under a real but superseded token, and a fence forged at the live
// token in its name, are both refused.
func TestConcurrentPromoteAndSupersedeHaveOneFencedWinner(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	propose(t, s, "old", "t", "the old fact")
	// A write with no lease still works (backward compatible).
	if err := s.Update(ctx, func(tx Tx) error {
		_, err := tx.InsertEntry(ctx, NewEntry{ID: "new", WorkspaceID: "ws1", Content: "the new fact"}, alice)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		writer string
		fence  Fence
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	// Both writers ask through the blocking acquisition the real path uses, so the loser
	// waits rather than failing at once, and its deadline is a lease decision on record.
	// Neither deadline is a clock: each writer's wait ends only when the test expires it,
	// after the winner holds the lease and the loser is known to be waiting, so a slow
	// first BEGIN IMMEDIATE on a loaded runner cannot turn the winner into a loser.
	auditBefore := countRows(t, s, "SELECT count(*) FROM write_fence_audit")
	polled := waitPolled(t)
	deadlines := map[string]*expiringCtx{"promoter": newExpiringCtx(ctx), "superseder": newExpiringCtx(ctx)}
	run := func(writer string, pid int) {
		<-start
		f, err := s.AcquireWriteFenceBlocking(deadlines[writer], "ws1", testHolder("host-a", pid, int64(pid), alive))
		results <- outcome{writer, f, err}
	}
	go run("promoter", 301)
	go run("superseder", 302)
	close(start)
	next := func(what string) outcome {
		t.Helper()
		select {
		case r := <-results:
			return r
		case <-time.After(60 * time.Second):
			t.Fatalf("no %s after 60s", what)
			return outcome{}
		}
	}
	winner := next("winner")
	if winner.err != nil {
		t.Fatalf("the first writer to finish was refused before any deadline: %+v", winner)
	}
	select {
	case <-polled:
	case <-time.After(60 * time.Second):
		t.Fatal("the loser never waited for the winner's live lease")
	}
	loserWriter := map[string]string{"promoter": "superseder", "superseder": "promoter"}[winner.writer]
	deadlines[loserWriter].expire()
	loser := next("loser")
	if loser.writer != loserWriter {
		t.Fatalf("expected exactly one winner: %+v %+v", winner, loser)
	}
	if !errors.Is(loser.err, ErrFenceHeld) {
		t.Fatalf("the loser was not refused with ErrFenceHeld: %v", loser.err)
	}
	loserPID := map[string]int{"promoter": 301, "superseder": 302}[loser.writer]
	loserName := testHolder("host-a", loserPID, int64(loserPID), alive).HolderName()
	audit, err := s.WriteFenceAudit(ctx, "ws1", int64(auditBefore), 100)
	if err != nil || len(audit) != 1 || audit[0].Outcome != FenceRefused || audit[0].Detail != "waited for the holder" ||
		audit[0].Holder != loserName || audit[0].PriorHolder != winner.fence.Holder {
		t.Fatalf("race audit = %+v, %v; want one waited-out refusal of %s against %s", audit, err, loserName,
			winner.fence.Holder)
	}

	// The winner's write commits under its token. Both writers issue the same
	// promote+supersede, so the operation is valid whichever one wins.
	if err := s.WithWriteFence(ctx, winner.fence, func(tx Tx) error {
		_, err := tx.SetPromotion(ctx, "new", Promotion{Status: StatusVerified, Promoted: true,
			VerificationMode: ModeSingleAgent}, bob)
		if err != nil {
			return err
		}
		return tx.Supersede(ctx, SupersedeInput{NewID: "new", OldIDs: []string{"old"}}, bob)
	}); err != nil {
		t.Fatalf("winner's promote+supersede: %v", err)
	}
	if old, err := s.GetEntry(ctx, "old"); err != nil || old.Lifecycle != LifecycleSuperseded {
		t.Fatalf("old lifecycle = %+v, %v", old, err)
	}
	// The loser's write is refused at the token comparison, not merely for carrying no
	// lease: it takes a real token once the winner released, a takeover that proves it
	// gone supersedes it, and its promote+supersede under that real, superseded token is
	// a StaleFenceError naming the token it presented.
	if err := s.ReleaseWriteFence(ctx, winner.fence); err != nil {
		t.Fatal(err)
	}
	loserFence, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", loserPID, int64(loserPID), alive))
	if err != nil {
		t.Fatalf("the loser's own acquire after the release: %v", err)
	}
	live, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 303, 303, probe(map[int]bool{loserPID: true}, nil)))
	if err != nil || live.Token != loserFence.Token+1 {
		t.Fatalf("takeover of the loser's lease = %+v, %v", live, err)
	}
	err = s.WithWriteFence(ctx, loserFence, func(tx Tx) error {
		if _, err := tx.SetPromotion(ctx, "new", Promotion{Status: StatusVerified, Promoted: true,
			VerificationMode: ModeSingleAgent}, bob); err != nil {
			return err
		}
		return tx.Supersede(ctx, SupersedeInput{NewID: "new", OldIDs: []string{"old"}}, bob)
	})
	var stale *StaleFenceError
	if !errors.Is(err, ErrConflict) || !errors.As(err, &stale) || stale.Presented == 0 ||
		stale.Presented != loserFence.Token || stale.Granted != live.Token {
		t.Fatalf("the superseded loser's write = %v, want a StaleFenceError presenting %d against %d", err,
			loserFence.Token, live.Token)
	}
	// A fence forged at the live token in the loser's name passes the token comparison and
	// is refused at the holder comparison: the token is right, the holder is not.
	forged := Fence{WorkspaceID: "ws1", Token: live.Token, Holder: loserFence.Holder}
	err = s.WithWriteFence(ctx, forged, func(tx Tx) error {
		return tx.Supersede(ctx, SupersedeInput{NewID: "new", OldIDs: []string{"old"}}, bob)
	})
	if !errors.Is(err, ErrConflict) || !errors.As(err, &stale) || stale.Presented != live.Token ||
		stale.Granted != live.Token || stale.Holder != live.Holder {
		t.Fatalf("a forged fence at the live token = %v, want a holder-mismatch StaleFenceError", err)
	}
	// And the other comparison alone: the live holder releases and takes the lease again,
	// so its earlier fence names the current holder but an earlier token, and is refused
	// at the token comparison.
	if err := s.ReleaseWriteFence(ctx, live); err != nil {
		t.Fatal(err)
	}
	again, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 303, 303, alive))
	if err != nil || again.Holder != live.Holder || again.Token <= live.Token {
		t.Fatalf("the holder's second take = %+v, %v; want %s at a token past %d", again, err, live.Holder, live.Token)
	}
	err = s.WithWriteFence(ctx, live, func(tx Tx) error {
		return tx.Supersede(ctx, SupersedeInput{NewID: "new", OldIDs: []string{"old"}}, bob)
	})
	if !errors.Is(err, ErrConflict) || !errors.As(err, &stale) || stale.Presented != live.Token ||
		stale.Granted != again.Token || stale.Holder != again.Holder {
		t.Fatalf("the same holder's earlier token = %v, want a token-mismatch StaleFenceError", err)
	}
}

// expiringCtx is a context whose deadline the test decides: it ends with
// context.DeadlineExceeded when expire is called, the error a real wait budget ends
// with, so a wait's end is a signal and not a race against the clock.
type expiringCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringCtx(parent context.Context) *expiringCtx {
	return &expiringCtx{Context: context.WithoutCancel(parent), done: make(chan struct{})}
}

func (c *expiringCtx) Done() <-chan struct{} { return c.done }

func (c *expiringCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *expiringCtx) expire() { c.once.Do(func() { close(c.done) }) }

// holdForTest takes the workspace lease as a live holder on host-a and returns it.
func holdForTest(t *testing.T, s *SQLStore, pid int) Fence {
	t.Helper()
	f, err := s.AcquireWriteFence(context.Background(), "ws1", testHolder("host-a", pid, int64(pid), alive))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// waitPolled sets fenceWaitHook for the test and returns a channel closed the first time
// a blocking acquirer is refused by a live holder: the signal that it is waiting.
func waitPolled(t *testing.T) <-chan struct{} {
	t.Helper()
	polled := make(chan struct{})
	var once sync.Once
	fenceWaitHook = func(string) { once.Do(func() { close(polled) }) }
	t.Cleanup(func() { fenceWaitHook = nil })
	return polled
}

// A blocking acquirer that waited a material time (fenceGrantAuditWait or longer) for a
// live holder is the winner of a contested take: its grant is audited, naming it and its
// token. The wait is driven on the store's clock after the waiter is known to have been
// refused once, so no sleep decides the outcome.
func TestContestedGrantAfterAMaterialWaitIsAudited(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openTestStore(t, clk)
	holder := holdForTest(t, s, 401)
	polled := waitPolled(t)
	type result struct {
		fence Fence
		err   error
	}
	done := make(chan result, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		f, err := s.AcquireWriteFenceBlocking(wctx, "ws1", testHolder("host-a", 402, 4002, alive))
		done <- result{f, err}
	}()
	<-polled
	clk.Advance(fenceGrantAuditWait + time.Second)
	if err := s.ReleaseWriteFence(ctx, holder); err != nil {
		t.Fatal(err)
	}
	won := <-done
	if won.err != nil || won.fence.Token <= holder.Token {
		t.Fatalf("contested acquire = %+v, %v (want a newer token than %d)", won.fence, won.err, holder.Token)
	}
	audit, _ := s.WriteFenceAudit(ctx, "ws1", 0, 200)
	if len(audit) != 1 || audit[0].Outcome != FenceGranted || audit[0].Holder != won.fence.Holder ||
		audit[0].Token != won.fence.Token || !strings.Contains(audit[0].Detail, "granted after waiting") {
		t.Fatalf("audit = %+v, want exactly the contested grant of %s/%d", audit, won.fence.Holder, won.fence.Token)
	}
}

// A grant after a wait shorter than fenceGrantAuditWait is an ordinary collision, not a
// decision: it leaves no row, so two processes sharing a workspace do not grow the
// append-only audit by a row per collided write.
func TestShortContestedWaitLeavesNoAuditRow(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, newClock()) // the store's clock stands still: the wait is 0
	holder := holdForTest(t, s, 401)
	polled := waitPolled(t)
	done := make(chan error, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, err := s.AcquireWriteFenceBlocking(wctx, "ws1", testHolder("host-a", 402, 4002, alive))
		done <- err
	}()
	<-polled
	if err := s.ReleaseWriteFence(ctx, holder); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("contested acquire: %v", err)
	}
	if n := countRows(t, s, "SELECT count(*) FROM write_fence_audit"); n != 0 {
		t.Fatalf("a sub-threshold contested grant left %d audit rows, want 0", n)
	}
}

// The default (transaction-lease) path leaves event data exactly as it was: no field is
// added to an event's provenance, so the wire shape (entry provenance, /context/active,
// the history) does not change. A caller that wants the generation on the event opts in
// with an explicit Actor.Fence.
func TestDefaultLeasePathDoesNotChangeEventData(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	f, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 401, 1, alive))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WithWriteFence(ctx, f, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "plain", WorkspaceID: "ws1", Content: "fenced"}, alice)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	evs, err := s.ListEvents(ctx, EventFilter{EntryID: "plain"})
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %+v, %v", evs, err)
	}
	if strings.Contains(string(evs[0].Data), "fence_token") {
		t.Fatalf("the default lease path added fence_token to the event: %s", evs[0].Data)
	}

	// The same write with an explicit Actor.Fence records it: that is the opt-in.
	actor := Actor{Principal: "alice", Fence: &f}
	if err := s.WithWriteFence(ctx, f, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "opted", WorkspaceID: "ws1", Content: "fenced"}, actor)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	evs, err = s.ListEvents(ctx, EventFilter{EntryID: "opted"})
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Data), `"fence_token":1`) {
		t.Fatalf("opted-in event = %+v, %v, want the fence token", evs, err)
	}
}

// A mutation that names a stale Actor.Fence is refused inside an ordinary Update too, so
// a caller that threads a lease through Actor gets the same protection.
func TestActorFenceRefusesStaleToken(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	first, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 501, 1, reaped))
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 502, 2, probe(map[int]bool{501: true}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	stale := Actor{Principal: "alice", Fence: &first}
	err = s.Update(ctx, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "stale", WorkspaceID: "ws1", Content: "x"}, stale)
		return e
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale actor fence = %v, want ErrConflict", err)
	}
	fresh := Actor{Principal: "alice", Fence: &second}
	if err := s.Update(ctx, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "fresh", WorkspaceID: "ws1", Content: "x"}, fresh)
		return e
	}); err != nil {
		t.Fatalf("live actor fence = %v", err)
	}
}

// Releasing a superseded fence must not clear the newer holder's lease.
func TestReleaseOfASupersededFenceIsANoOp(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	old, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 601, 1, reaped))
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 602, 2, probe(map[int]bool{601: true}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseWriteFence(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckWriteFence(ctx, next); err != nil {
		t.Fatalf("the newer holder's lease was cleared: %v", err)
	}
}

// A release frees the lease, and the next acquirer gets a fresh token, so a write held
// from before the release is refused.
func TestReleaseAdvancesTheToken(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	f, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 701, 1, alive))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseWriteFence(ctx, f); err != nil {
		t.Fatal(err)
	}
	g, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 702, 2, alive))
	if err != nil || g.Token <= f.Token {
		t.Fatalf("re-acquire = %+v, %v (must be newer than %d)", g, err, f.Token)
	}
	if err := s.CheckWriteFence(ctx, f); !errors.Is(err, ErrConflict) {
		t.Fatalf("an old fence checked clean after release: %v", err)
	}
}

// The audit table is append-only: no policy, bug or caller can rewrite or drop a
// decision.
func TestFenceAuditIsAppendOnly(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 801, 1, alive)); err != nil {
		t.Fatal(err)
	}
	// A refusal writes one audited decision, so UPDATE and DELETE have a row to touch (a
	// statement over an empty table fires no trigger).
	if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 802, 2, alive)); !errors.Is(err, ErrFenceHeld) {
		t.Fatalf("second acquire = %v, want ErrFenceHeld", err)
	}
	for _, q := range []string{
		"UPDATE write_fence_audit SET detail = 'rewritten'",
		"DELETE FROM write_fence_audit",
	} {
		if err := s.Update(ctx, func(tx Tx) error {
			_, err := tx.(*txn).exec(ctx, q)
			return err
		}); !errors.Is(err, ErrAppendOnly) {
			t.Fatalf("%q = %v, want ErrAppendOnly", q, err)
		}
	}
}

// A lease held by a killed process is reclaimed by the next acquisition on this host,
// and the audit names the dead holder.
const fenceHelperEnv = "GOVSTORE_FENCE_HELPER"

// fenceHelperReleaseEnv, when set, makes the helper release its lease after one line on
// stdin instead of holding it until killed.
const fenceHelperReleaseEnv = "GOVSTORE_FENCE_HELPER_RELEASE"

// TestFenceHelperProcess blocks holding the workspace lease until SIGKILLed.
func TestFenceHelperProcess(t *testing.T) {
	path := os.Getenv(fenceHelperEnv)
	if path == "" {
		t.Skip("helper process only")
	}
	ctx := context.Background()
	s, err := Open(ctx, path, Options{BusyTimeout: testBusyTimeout})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	held, err := s.AcquireWriteFence(ctx, "ws1", CurrentProcessFence())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// The parent reads the recorded start marker from the lease row, so a start marker of
	// 0 (a platform that cannot report one) is asserted against explicitly by the caller
	// rather than assumed away here.
	info, err := s.WriteLease(ctx, "ws1")
	if err != nil {
		t.Fatalf("read lease: %v", err)
	}
	os.Stdout.WriteString(fmt.Sprintf("held %s\n", info.Holder))
	if os.Getenv(fenceHelperReleaseEnv) == "" {
		time.Sleep(time.Hour)
		_ = s.Close()
		return
	}
	// Release on the parent's word: one line on stdin.
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatalf("read release signal: %v", err)
	}
	if err := s.ReleaseWriteFence(ctx, held); err != nil {
		t.Fatalf("release: %v", err)
	}
	_ = s.Close()
}

// startFenceHelper starts TestFenceHelperProcess on the store at path and returns once
// the helper reports the workspace lease as held.
func startFenceHelper(t *testing.T, path string, stdin io.Reader, env ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFenceHelperProcess$", "-test.count=1")
	cmd.Env = append(append(os.Environ(), fenceHelperEnv+"="+path), env...)
	cmd.Stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() {
		buf := make([]byte, 64)
		n, _ := stdout.Read(buf)
		if strings.Contains(string(buf[:n]), "held") {
			close(ready)
		}
	}()
	select {
	case <-ready:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("helper never reported its lease")
	}
	return cmd
}

func TestKilledHolderLeaseIsReclaimed(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a helper process")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gov.db")
	cmd := startFenceHelper(t, path, nil)
	if err := cmd.Process.Kill(); err != nil { // SIGKILL: no clean release
		t.Fatal(err)
	}
	_ = cmd.Wait()

	s, err := Open(ctx, path, Options{BusyTimeout: testBusyTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f, err := s.AcquireWriteFenceBlocking(ctx, "ws1", CurrentProcessFence())
	if err != nil {
		t.Fatalf("reclaim after kill: %v", err)
	}
	if f.Token != 2 || f.Machine == "" {
		t.Fatalf("reclaim = %+v, want token 2 recorded under an installation identity", f)
	}
	audit, err := s.WriteFenceAudit(ctx, "ws1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var reclaimed *FenceAudit
	for i := range audit {
		if audit[i].Outcome == FenceReclaimed {
			reclaimed = &audit[i]
		}
	}
	if reclaimed == nil || !strings.Contains(reclaimed.Detail, "gone") {
		t.Fatalf("reclaim audit = %+v", audit)
	}
}

// Two processes on one installation collide on a workspace: the parent waits a moment
// for the helper's live lease and gets it when the helper releases. That wait is far
// below fenceGrantAuditWait, so it is an ordinary collision and leaves no audit row.
func TestTwoProcessSubThresholdWaitLeavesNoAuditRow(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a helper process")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gov.db")
	release, signal := io.Pipe()
	cmd := startFenceHelper(t, path, release, fenceHelperReleaseEnv+"=1")
	t.Cleanup(func() { _ = signal.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })

	s, err := Open(ctx, path, Options{BusyTimeout: testBusyTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	polled := waitPolled(t)
	type result struct {
		fence Fence
		err   error
	}
	done := make(chan result, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		f, err := s.AcquireWriteFenceBlocking(wctx, "ws1", CurrentProcessFence())
		done <- result{f, err}
	}()
	select {
	case <-polled: // the parent has found the helper's lease alive at least once
	case r := <-done:
		t.Fatalf("the parent acquired without waiting for the helper: %+v, %v", r.fence, r.err)
	}
	if _, err := signal.Write([]byte("release\n")); err != nil {
		t.Fatal(err)
	}
	_ = signal.Close() // EOF ends the copy into the helper's stdin, so Wait can return
	r := <-done
	if r.err != nil || r.fence.Token < 2 {
		t.Fatalf("acquire after the helper's release = %+v, %v", r.fence, r.err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper: %v", err)
	}
	if n := countRows(t, s, "SELECT count(*) FROM write_fence_audit"); n != 0 {
		audit, _ := s.WriteFenceAudit(ctx, "ws1", 0, 100)
		t.Fatalf("a sub-threshold two-process wait left %d audit rows, want 0: %+v", n, audit)
	}
}

// A free lease can never be asserted by a synthesized token: a Fence with no holder, or a
// released lease, is refused, so "a token is granted, never assumed" holds.
func TestAFreeLeaseCannotBeAsserted(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	f, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 311, 1, alive))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseWriteFence(ctx, f); err != nil {
		t.Fatal(err)
	}
	// The released row is at token N+1 with holder "". A hand-built fence at that token
	// with no holder is refused.
	forged := Fence{WorkspaceID: "ws1", Token: f.Token + 1}
	if err := s.WithWriteFence(ctx, forged, func(tx Tx) error { return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("a zero-holder fence against a released lease was accepted: %v", err)
	}
	// A zero-holder fence against a live lease is refused too.
	live, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 312, 2, alive))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WithWriteFence(ctx, Fence{WorkspaceID: "ws1", Token: live.Token}, func(tx Tx) error {
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "assumed", WorkspaceID: "ws1", Content: "x"}, alice)
		return e
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a zero-holder fence against a live lease was accepted: %v", err)
	}
	if _, err := s.GetEntry(ctx, "assumed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a zero-holder fence wrote: %v", err)
	}
}

// ClearWriteFence frees a lease stuck on an unknowable holder, advancing the token, and
// records the reason as an audited refusal; the stuck holder's next write is refused.
func TestOperatorClearsAStuckLease(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	// start marker 0: no later acquirer can prove this holder gone, so it is stuck.
	stuck, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 401, 0, alive))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireWriteFenceBlocking(ctx, "ws1", testHolder("host-b", 402, 9, probe(nil, nil))); !errors.Is(err, ErrFenceHeld) {
		t.Fatalf("a stuck lease was taken over: %v", err)
	}
	info, err := s.WriteLease(ctx, "ws1")
	if err != nil || info.Token != stuck.Token || info.Holder == "" {
		t.Fatalf("lease before clear = %+v, %v", info, err)
	}
	cleared, err := s.ClearWriteFence(ctx, "ws1", "holder host is gone")
	if err != nil || cleared.Token <= stuck.Token {
		t.Fatalf("clear = %+v, %v", cleared, err)
	}
	if info, _ := s.WriteLease(ctx, "ws1"); info.Holder != "" || info.Token != cleared.Token {
		t.Fatalf("lease after clear = %+v", info)
	}
	audit, err := s.WriteFenceAudit(ctx, "ws1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var cleared0 *FenceAudit
	for i := range audit {
		if strings.Contains(audit[i].Detail, "operator cleared") {
			cleared0 = &audit[i]
		}
	}
	if cleared0 == nil || cleared0.Outcome != FenceRefused {
		t.Fatalf("clear audit = %+v", audit)
	}
	// the stuck holder's own token is now stale
	if err := s.WithWriteFence(ctx, stuck, func(tx Tx) error { return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("the stuck holder's write after the clear = %v", err)
	}
	// an empty reason is refused
	if _, err := s.ClearWriteFence(ctx, "ws1", "  "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("clear with no reason = %v, want ErrInvalid", err)
	}
}

// The routine governance write path does not grow the append-only audit: a propose, a
// verify and a release add no rows, so a store with many memories does not accumulate
// two audit rows per write for no decision value.
func TestRoutineGovernanceWritesDoNotGrowTheAudit(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	for i := range 5 {
		f, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 500+i, int64(i+1), alive))
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if err := s.WithWriteFence(ctx, f, func(tx Tx) error {
			_, e := tx.InsertEntry(ctx, NewEntry{ID: fmt.Sprintf("e%d", i), WorkspaceID: "ws1", Content: "x"}, alice)
			return e
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReleaseWriteFence(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, s, "SELECT count(*) FROM write_fence_audit"); n != 0 {
		t.Fatalf("routine writes left %d audit rows, want 0", n)
	}
}

// A whole fenced transaction from a superseded writer writes nothing: the token is
// checked before the callback, so even a multi-write callback cannot half-apply.
func TestSupersededFencerWritesNothing(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, nil)
	old, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 951, 1, reaped))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 952, 2, probe(map[int]bool{951: true}, nil))); err != nil {
		t.Fatal(err)
	}
	err = s.WithWriteFence(ctx, old, func(tx Tx) error {
		if _, e := tx.InsertEntry(ctx, NewEntry{ID: "half-1", WorkspaceID: "ws1", Content: "x"}, alice); e != nil {
			return e
		}
		_, e := tx.InsertEntry(ctx, NewEntry{ID: "half-2", WorkspaceID: "ws1", Content: "y"}, alice)
		return e
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("superseded fenced write = %v, want ErrConflict", err)
	}
	for _, id := range []string{"half-1", "half-2"} {
		if _, err := s.GetEntry(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s was written by a superseded writer: %v", id, err)
		}
	}
}

// A lease and its token survive a reopen, so a restart does not reset fencing.
func TestLeaseSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gov.db")
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", 901, 1, reaped))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s2, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.CheckWriteFence(ctx, f); err != nil {
		t.Fatalf("the lease did not survive reopen: %v", err)
	}
	if err := s2.CheckWriteFence(ctx, Fence{WorkspaceID: "ws1", Token: f.Token - 1, Holder: f.Holder}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale token after reopen = %v", err)
	}
}
