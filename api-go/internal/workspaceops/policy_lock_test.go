package workspaceops

import (
	"testing"
	"time"
)

// The policy and disposition stores are load-modify-write, so each write must take the
// store's lock. These tests hold the store lock and assert the write waits for it:
// with no lock in the setter the write returns while the key is held, which is exactly
// the lost-update window. The wait is released from another goroutine once the setter
// is seen blocked, and the write is then allowed to finish.
func TestPolicyWriteWaitsForTheStoreLock(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, false)
	assertSetterWaitsForTheStoreLock(t, policyPath(dataDir, workspaceID), func() error {
		_, err := SetWorkspacePolicy(dataDir, workspaceID, "pol-lock", WorkspacePolicy{})
		return err
	})
}

func TestDispositionWriteWaitsForTheStoreLock(t *testing.T) {
	dataDir, workspaceID, _, _ := writeIssueContextFixture(t, false)
	assertSetterWaitsForTheStoreLock(t, securityDispositionsPath(dataDir, workspaceID), func() error {
		_, err := SetSecurityDisposition(dataDir, workspaceID, "f-lock", "disp-lock", SecurityDisposition{
			Disposition: "confirmed", Exploitability: "none",
		})
		return err
	})
}

// assertSetterWaitsForTheStoreLock holds key's store lock, starts write, and reports
// whether write was still running when the lock was held. It fails when write returned
// before the lock was released (no lock in the setter).
func assertSetterWaitsForTheStoreLock(t *testing.T, key string, write func() error) {
	t.Helper()
	unlock, err := lockStore(key)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- write() }()
	// A floor, not a synchronisation: a setter with no lock finishes this span of file
	// I/O well inside it. A setter that locks sleeps inside its cross-process flock
	// wait, so the platform's scheduler sees the goroutine block, which makes the
	// bounded observation reliable in practice (as the sibling sleep-based lock tests
	// note, it is a floor, not a proof). A wedged write is bounded too, so a setter that
	// never returns cannot hang the suite: after two bounded waits the test fails with
	// the reason.
	var returned error
	select {
	case err := <-done:
		t.Fatalf("write finished while the store lock was held (no lock in the setter): %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case returned = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("write did not finish after the store lock was released (deadlock in the setter)")
	}
	if returned != nil {
		t.Fatalf("write after the lock was released: %v", returned)
	}
}
