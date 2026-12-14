//go:build linux

package govstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A holder that was killed but never reaped (a zombie) is gone: kill(pid, 0) still
// succeeds for it and its start marker still matches, but it can never write again, so
// its lease is reclaimed instead of making every other writer wait it out.
func TestZombieHolderLeaseIsReclaimed(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a helper process")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gov.db")
	cmd := startFenceHelper(t, path, nil)
	pid := cmd.Process.Pid
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// Not reaped until the test ends: the helper stays a zombie meanwhile.
	t.Cleanup(func() { _ = cmd.Wait() })
	// The leader reads Z as soon as it exits, while its other threads may still be
	// exiting: until the status counts the leader alone the process is not proven gone
	// (zombieProcessGone), so wait for both.
	deadline := time.Now().Add(30 * time.Second)
	for {
		state, _, ok := readProcStat(pid)
		if ok && state == 'Z' && zombieProcessGone(readProcStatus(pid)) {
			break
		}
		if time.Now().After(deadline) {
			status, _ := readProcStatus(pid)
			t.Fatalf("helper %d never became a whole-process zombie (state %q, ok %v, status %q)", pid, state, ok, status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if gone, known := platformProcessGone(pid, 0); !gone || !known {
		t.Fatalf("a zombie holder reads gone=%v known=%v, want gone", gone, known)
	}

	s, err := Open(ctx, path, Options{BusyTimeout: testBusyTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	f, err := s.AcquireWriteFenceBlocking(wctx, "ws1", CurrentProcessFence())
	if err != nil {
		t.Fatalf("reclaim from a zombie holder: %v", err)
	}
	if f.Token != 2 {
		t.Fatalf("reclaim = %+v, want token 2", f)
	}
	audit, err := s.WriteFenceAudit(ctx, "ws1", 0, 100)
	if err != nil || len(audit) != 1 || audit[0].Outcome != FenceReclaimed || !strings.Contains(audit[0].Detail, "gone") {
		t.Fatalf("zombie reclaim audit = %+v, %v", audit, err)
	}
}

// platformProcessGone takes a zombie as gone only when its status counts one thread: a
// thread-group leader that exited while other threads run also reads Z, keeps its start
// marker and answers kill(pid, 0), and it is a live holder whose lease must be waited
// for. The kernel will not produce that state on demand, so the /proc readers are stood
// in for a live pid (this test process) reading Z with a matching marker.
func TestZombieLeaderWithLiveThreadsIsNotGone(t *testing.T) {
	pid := os.Getpid()
	const marker int64 = 424242
	stat, status := procStatOf, procStatusOf
	t.Cleanup(func() { procStatOf, procStatusOf = stat, status })
	procStatOf = func(int) (byte, int64, bool) { return 'Z', marker, true }
	threads := "3"
	procStatusOf = func(int) (string, bool) {
		return "Name:\txmustard-api\nState:\tZ (zombie)\nThreads:\t" + threads + "\n", true
	}
	if gone, known := platformProcessGone(pid, marker); gone || !known {
		t.Fatalf("a Z leader with 3 threads reads gone=%v known=%v, want alive", gone, known)
	}
	if gone, known := platformProcessGone(pid, 0); gone || !known {
		t.Fatalf("a Z leader with 3 threads and no recorded marker reads gone=%v known=%v, want alive", gone, known)
	}
	// The stand-ins are what the probe reads: the same zombie counting one thread is gone.
	threads = "1"
	if gone, known := platformProcessGone(pid, marker); !gone || !known {
		t.Fatalf("a whole-process Z reads gone=%v known=%v, want gone", gone, known)
	}
}

// A refusal takeFence decided keeps its own reason and is audited as itself even when the
// wait's context ended while it was being decided: only a context error (or a driver
// error raised as the context ended) is the wait ending. Here the asker's hook ends the
// context and cannot tell, and the platform probe cannot read the live holder's start
// marker (the /proc reader is stood in), so the decision is "holder unreadable". Read as
// a wait ending it would have become "waited for the holder" on a deadline, or an
// unaudited "caller cancelled" on a cancellation.
func TestDecidedRefusalKeepsItsReasonWhenTheWaitEnds(t *testing.T) {
	stat := procStatOf
	t.Cleanup(func() { procStatOf = stat })
	procStatOf = func(int) (byte, int64, bool) { return 0, 0, false }
	for _, name := range []string{"deadline", "cancel"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := openTestStore(t, nil)
			// The holder is this live process under a marker the probe cannot read back.
			if _, err := s.AcquireWriteFence(ctx, "ws1", testHolder("host-a", os.Getpid(), 424243, alive)); err != nil {
				t.Fatal(err)
			}
			var wctx context.Context
			var end func()
			if name == "deadline" {
				e := newExpiringCtx(ctx)
				wctx, end = e, e.expire
			} else {
				c, cancel := context.WithCancel(ctx)
				defer cancel()
				wctx, end = c, cancel
			}
			hook := func(int, int64) (bool, bool) { end(); return false, false }
			_, err := s.AcquireWriteFenceBlocking(wctx, "ws1", testHolder("host-a", 999, 1, hook))
			if wctx.Err() == nil {
				t.Fatal("the hook did not end the wait's context")
			}
			var held *FenceHolderError
			if !errors.As(err, &held) || held.Reason != "holder unreadable" {
				t.Fatalf("acquire = %v, want the decided \"holder unreadable\" refusal", err)
			}
			audit, err := s.WriteFenceAudit(ctx, "ws1", 0, 100)
			if err != nil || len(audit) != 1 || audit[0].Outcome != FenceRefused || audit[0].Detail != "holder unreadable" {
				t.Fatalf("audit = %+v, %v; want the one refusal under its own reason", audit, err)
			}
		})
	}
}
