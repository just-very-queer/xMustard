package govstore

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The /proc/<pid>/stat parser reads the state and the start time past a comm field that
// itself holds spaces and ')', and a zombie or dead state reads as gone.
func TestParseProcStat(t *testing.T) {
	tail := " 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 424242 20 21"
	cases := []struct {
		line  string
		state byte
		start int64
		ok    bool
		gone  bool
	}{
		{"1234 (xmustard-api) S" + tail, 'S', 424242, true, false},
		{"1234 (a) b) (c) R" + tail, 'R', 424242, true, false},
		{"1234 (xmustard-api) Z" + tail, 'Z', 424242, true, true},
		{"1234 (xmustard-api) X" + tail, 'X', 424242, true, true},
		{"1234 (xmustard-api) x" + tail, 'x', 424242, true, true},
		{"1234 (xmustard-api) D" + tail, 'D', 424242, true, false},
		// truncated, no comm parentheses, not one state letter, no start time
		{"1234 (xmustard-api) Z 1 2", 0, 0, false, false},
		{"1234 xmustard-api Z" + tail, 0, 0, false, false},
		{"1234 (xmustard-api) Zz" + tail, 0, 0, false, false},
		{"1234 (xmustard-api) S" + strings.Replace(tail, "424242", "0", 1), 0, 0, false, false},
	}
	for _, c := range cases {
		state, start, ok := parseProcStat(c.line)
		if state != c.state || start != c.start || ok != c.ok {
			t.Fatalf("parseProcStat(%q) = %q, %d, %v; want %q, %d, %v", c.line, state, start, ok, c.state, c.start, c.ok)
		}
		if ok && procStateGone(state) != c.gone {
			t.Fatalf("procStateGone(%q) = %v, want %v", state, !c.gone, c.gone)
		}
	}
	// darwin: only SZOMB (5) is gone; SIDL..SSTOP (1..4) are processes that can run.
	for stat := int8(1); stat <= 5; stat++ {
		if got := darwinStatGone(stat); got != (stat == 5) {
			t.Fatalf("darwinStatGone(%d) = %v", stat, got)
		}
	}
}

// The installation identity is the machine id in the initial pid namespace, and carries
// the pid namespace outside it (with the hostname standing in for a missing machine id).
func TestQualifyMachineID(t *testing.T) {
	cases := []struct{ id, ns, host, want string }{
		{"abc", initPidNamespace, "h", "abc"},
		{"abc", "", "h", "abc"},
		{"", initPidNamespace, "h", ""},
		{"abc", "pid:[4026532001]", "h", "abc/pid:[4026532001]"},
		{"", "pid:[4026532001]", "h", "host:h/pid:[4026532001]"},
		// /proc/self/ns/pid unreadable: qualified as an unknown namespace, never bare
		{"abc", unknownPidNamespace, "h", "abc/pid:[unknown]"},
		{"", unknownPidNamespace, "h", "host:h/pid:[unknown]"},
	}
	for _, c := range cases {
		got := qualifyMachineID(c.id, c.ns, c.host)
		if got != c.want {
			t.Fatalf("qualifyMachineID(%q, %q, %q) = %q, want %q", c.id, c.ns, c.host, got, c.want)
		}
		if pidNamespaced(got) != (c.ns != "" && c.ns != initPidNamespace) {
			t.Fatalf("pidNamespaced(%q) = %v", got, pidNamespaced(got))
		}
		if pidNamespaceUnknown(got) != (c.ns == unknownPidNamespace) {
			t.Fatalf("pidNamespaceUnknown(%q) = %v", got, pidNamespaceUnknown(got))
		}
	}
}

// Linux shows Z for a thread-group leader that exited while its other threads run: only a
// zombie whose status counts a single thread is a process that has exited, and an
// unreadable or malformed status proves nothing.
func TestZombieProcessGoneNeedsOneThread(t *testing.T) {
	status := func(threads string) string {
		return "Name:\txmustard-api\nState:\tZ (zombie)\nTgid:\t1234\nThreads:\t" + threads + "\nSigQ:\t0/63428\n"
	}
	cases := []struct {
		status   string
		readable bool
		gone     bool
	}{
		{status("1"), true, true},
		{status("7"), true, false},                      // the leader exited, other threads still run
		{status("0"), true, false},                      // not a count a live kernel reports
		{status("x"), true, false},                      // malformed
		{"Name:\tx\nState:\tZ (zombie)\n", true, false}, // no Threads line
		{status("1"), false, false},                     // unreadable: reaped or masked, unknown
	}
	for _, c := range cases {
		if got := zombieProcessGone(c.status, c.readable); got != c.gone {
			t.Fatalf("zombieProcessGone(%q, %v) = %v, want %v", c.status, c.readable, got, c.gone)
		}
	}
}

// A holder whose pid namespace was unreadable is never probed by pid, even by an asker
// with the very same identity string: both may number their pids apart. It is refused as
// one on another installation; the same process re-entering its own lease still matches
// when it recorded a start marker, and does not when neither side has one (two containers
// both running as pid 1 behind a masked /proc).
func TestUnknownPidNamespaceHolderIsNeverProbed(t *testing.T) {
	machine := qualifyMachineID("abc", unknownPidNamespace, "h")
	l := leaseRow{holder: "h:42", pid: 42, startMarker: 7, host: "h", machine: machine}
	probed := false
	asker := FenceHolder{PID: 43, Host: "h", Machine: machine, StartMarker: 8,
		ProvenGone: func(int, int64) (bool, bool) { probed = true; return true, true }}
	// Equal identity strings: the only case that reaches the unknown-namespace check, so
	// this is the case that covers it.
	gone, known, reason := holderGone(l, asker)
	if gone || known || reason != "holder on another host" || probed {
		t.Fatalf("holderGone = %v, %v, %q (probed %v); want refused unprobed", gone, known, reason, probed)
	}
	// A marker on one side only never gets that far: the identity strings differ, or the
	// hostname fallback refuses a namespaced side, so sameInstallation already separates
	// them and holderGone answers "another host" before any probe.
	for _, holderMachine := range []string{"abc", ""} {
		one := l
		one.machine = holderMachine
		if sameInstallation(one, asker) {
			t.Fatalf("holder %q and an unknown-namespace asker compare as one installation", holderMachine)
		}
	}
	self := FenceHolder{PID: 42, Host: "h", Machine: machine, StartMarker: 7}
	if !isSameProcess(l, self) {
		t.Fatal("the holder itself no longer recognises its own lease")
	}

	// Two containers, one volume, one baked-in machine id, a masked /proc: both record
	// the unknown namespace, pid 1 and no start marker. The second is not the first
	// re-entering its lease: it is refused and never handed the holder's token.
	ctx := context.Background()
	s := openTestStore(t, nil)
	first := FenceHolder{PID: 1, Host: "h", Machine: machine, ProvenGone: func(int, int64) (bool, bool) { return true, true }}
	held, err := s.AcquireWriteFence(ctx, "ws1", first)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	if isSameProcess(leaseRow{holder: held.Holder, pid: 1, host: "h", machine: machine}, second) {
		t.Fatal("pid 1 with no start marker under an unknown namespace reads as re-entry")
	}
	got, err := s.AcquireWriteFence(ctx, "ws1", second)
	var refused *FenceHolderError
	if !errors.As(err, &refused) || refused.Reason != "holder on another host" || got.Token == held.Token {
		t.Fatalf("second container's acquire = %+v, %v; want a refusal as another host, not token %d", got, err,
			held.Token)
	}
	if info, _ := s.WriteLease(ctx, "ws1"); info.Token != held.Token || info.Holder != held.Holder {
		t.Fatalf("the first container's lease moved: %+v, want %+v", info, held)
	}

	// Even an equal non-zero start marker is not re-entry from another hostname: two such
	// containers can start the API as the same pid at the same tick, and the baked-in
	// machine id leaves only the hostname to tell them apart.
	if isSameProcess(l, FenceHolder{PID: 42, Host: "h2", Machine: machine, StartMarker: 7}) {
		t.Fatal("the same pid and marker on another hostname reads as re-entry")
	}
	s2 := openTestStore(t, nil)
	marked := FenceHolder{PID: 1, Host: "h", Machine: machine, StartMarker: 7,
		ProvenGone: func(int, int64) (bool, bool) { return true, true }}
	owned, err := s2.AcquireWriteFence(ctx, "ws1", marked)
	if err != nil {
		t.Fatal(err)
	}
	twin := marked
	twin.Host = "h2"
	got, err = s2.AcquireWriteFence(ctx, "ws1", twin)
	if !errors.As(err, &refused) || refused.Reason != "holder on another host" || got.Token == owned.Token {
		t.Fatalf("a twin on host h2 with the holder's pid and marker = %+v, %v; want a refusal as another host, "+
			"not token %d", got, err, owned.Token)
	}
	if info, _ := s2.WriteLease(ctx, "ws1"); info.Token != owned.Token || info.Holder != owned.Holder {
		t.Fatalf("the marked holder's lease moved: %+v, want %+v", info, owned)
	}
	// The holder itself, on its own hostname, still re-enters.
	if again, err := s2.AcquireWriteFence(ctx, "ws1", marked); err != nil || again.Token != owned.Token {
		t.Fatalf("the marked holder's own re-entry = %+v, %v; want token %d", again, err, owned.Token)
	}
}
