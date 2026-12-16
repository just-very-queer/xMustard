package rustcore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xmustard/api-go/internal/budget"
)

// replaceFlowsCall swaps the build call for the test's and forgets every root's retry
// time, before and after.
func replaceFlowsCall(t *testing.T, f func(ctx context.Context, root string) ([]byte, error)) {
	t.Helper()
	prev := flowsCall
	flowsCall = f
	forgetFlowsTries()
	t.Cleanup(func() {
		flowsCall = prev
		forgetFlowsTries()
	})
}

func forgetFlowsTries() {
	for _, m := range []*sync.Map{&flowsLastTry, &flowsBuiltGen, &flowsFailedGen} {
		m.Range(func(k, _ any) bool {
			m.Delete(k)
			return true
		})
	}
}

func notInFlight(root string) func() bool {
	return func() bool {
		_, busy := flowsInFlight.Load(root)
		return !busy
	}
}

const pendingImpact = `{"risk":"LOW","affected_flows":null,"epistemic":{"completeness":"exact","causes":{"flows_unavailable:pending":1}}}`

// C-FLOWS: an impact or changes answer whose flow index is not stored yet starts the
// build for its root (the first positional argument past the flags), once while it runs;
// an answer without the pending cause, or of another subcommand, starts nothing.
func TestAPendingImpactStartsOneFlowsBuildForItsRoot(t *testing.T) {
	gate := make(chan struct{})
	var mu sync.Mutex
	var roots []string
	replaceFlowsCall(t, func(ctx context.Context, root string) ([]byte, error) {
		mu.Lock()
		roots = append(roots, root)
		mu.Unlock()
		<-gate
		return []byte(`{"outcome":"built","flows":2}`), nil
	})
	calls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(roots)
	}
	built := flowsStats.built.Load()
	impact := []string{"impact", "--identity-key=k", "--depth=3", "/repo", "ws", "Shared"}
	noteFlowsPending("symbolgraph", impact, []byte(pendingImpact))
	waitFor(t, "the build", 5*time.Second, func() bool { return calls() == 1 })
	noteFlowsPending("symbolgraph", impact, []byte(pendingImpact)) // running: dropped
	noteFlowsPending("symbolgraph", []string{"changes", "--scope=all", "/repo", "ws"}, []byte(pendingImpact))
	close(gate)
	waitFor(t, "the build to finish", 5*time.Second, func() bool { return flowsStats.built.Load() == built+1 })
	waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
	if n := calls(); n != 1 {
		t.Fatalf("%d builds for one root in flight, want 1", n)
	}
	if roots[0] != "/repo" {
		t.Fatalf("built %q, want the impact's root", roots[0])
	}
	// a stored build leaves no retry wait: the next pending answer of a new generation
	// builds again, scope= included
	noteFlowsPending("symbolgraph", []string{"changes", "--scope=all", "/repo", "ws"},
		[]byte(`{"affected":{"epistemic":{"causes":{"flows_unavailable:pending":1}}},"freshness":{"snapshot_generation":2}}`))
	waitFor(t, "the next build", 5*time.Second, func() bool { return calls() == 2 })
	waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))

	for _, c := range []struct {
		sub  string
		args []string
		out  string
	}{
		{"symbolgraph", impact, `{"risk":"HIGH","affected_flows":[],"epistemic":{"causes":{}}}`},
		{"symbolgraph", impact, `{"epistemic":{"causes":{"flows_unavailable:steps":1}}}`},
		{"symbolgraph", []string{"trace", "/repo", "ws", "a", "b"}, pendingImpact},
		{"index", []string{"flows", "/repo"}, pendingImpact},
	} {
		noteFlowsPending(c.sub, c.args, []byte(c.out))
	}
	time.Sleep(50 * time.Millisecond)
	if n := calls(); n != 2 {
		t.Fatalf("an answer that is not a pending impact started a build: %d calls", n)
	}
}

// The trigger is the cause itself, read from epistemic.causes (affected.epistemic.causes
// for changes), not the cause's text anywhere in the answer.
func TestOnlyThePendingCauseStartsAFlowsBuild(t *testing.T) {
	var calls atomic.Int64
	replaceFlowsCall(t, func(ctx context.Context, root string) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"outcome":"built"}`), nil
	})
	impact := []string{"impact", "/repo", "ws", "X"}
	for _, out := range []string{
		`{"affected_flows":[{"label":"flows_unavailable:pending"}],"epistemic":{"causes":{}}}`,
		`{"risk_note":"x","epistemic":{"causes":{"flows_unavailable:steps":1}},"label":"flows_unavailable:pending"}`,
		`{"changed_symbols":[{"name":"flows_unavailable:pending"}],"affected":{"epistemic":{"causes":{}}}}`,
		`not json "flows_unavailable:pending"`,
	} {
		noteFlowsPending("symbolgraph", impact, []byte(out))
	}
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("the cause's text outside epistemic.causes started %d builds", n)
	}
	noteFlowsPending("symbolgraph", []string{"changes", "--scope=all", "/repo", "ws"},
		[]byte(`{"affected":{"epistemic":{"causes":{"flows_unavailable:pending":1}}}}`))
	waitFor(t, "the changes answer's build", 5*time.Second, func() bool { return calls.Load() == 1 })
	waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
}

// A pending answer computed just before the build stored its index can arrive after the
// build left flowsInFlight. Its generation is no newer than the one the build stored, so it
// starts no second build; a pending answer of a newer generation does.
func TestALatePendingAnswerOfABuiltGenerationStartsNoBuild(t *testing.T) {
	var calls atomic.Int64
	replaceFlowsCall(t, func(ctx context.Context, root string) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"command":"flow-index","outcome":"built","generation":7}`), nil
	})
	pendingAt := func(gen int) []byte {
		return []byte(`{"affected_flows":null,"epistemic":{"causes":{"flows_unavailable:pending":1}},"freshness":{"snapshot_generation":` + strconv.Itoa(gen) + `}}`)
	}
	impact := []string{"impact", "/repo", "ws", "X"}
	noteFlowsPending("symbolgraph", impact, pendingAt(7))
	waitFor(t, "the build", 5*time.Second, func() bool { return calls.Load() == 1 })
	waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
	for _, gen := range []int{6, 7} {
		noteFlowsPending("symbolgraph", impact, pendingAt(gen))
	}
	// an answer that names no generation cannot be told from a late one: inside the
	// window it starts nothing either
	noteFlowsPending("symbolgraph", impact, []byte(`{"affected_flows":null,"epistemic":{"causes":{"flows_unavailable:pending":1}}}`))
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("a late pending answer of a built generation started a build: %d calls", n)
	}
	noteFlowsPending("symbolgraph", impact, pendingAt(8))
	waitFor(t, "the next generation's build", 5*time.Second, func() bool { return calls.Load() == 2 })
	waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
}

// The stored flow index is keyed by the graph segment and the core's version, not by the
// generation number, so the late-answer guard holds only for flowsRetry after a build
// stored. Past it, a pending answer of the same generation (a segment rewritten at that
// generation, or a core binary replaced under the API) or of an older one (a store rebuilt
// from generation 1) starts a build; and the entry a build leaves is its own generation,
// even when it is lower than the one before.
func TestAPendingAnswerOfABuiltGenerationStartsABuildPastTheRaceWindow(t *testing.T) {
	var calls atomic.Int64
	var answerGen atomic.Int64
	answerGen.Store(1)
	replaceFlowsCall(t, func(ctx context.Context, root string) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"command":"flow-index","outcome":"built","generation":` + strconv.FormatInt(answerGen.Load(), 10) + `}`), nil
	})
	pendingAt := func(gen int) []byte {
		return []byte(`{"affected_flows":null,"epistemic":{"causes":{"flows_unavailable:pending":1}},"freshness":{"snapshot_generation":` + strconv.Itoa(gen) + `}}`)
	}
	impact := []string{"impact", "/repo", "ws", "X"}
	settled := func(want int64) {
		t.Helper()
		waitFor(t, "the build", 5*time.Second, func() bool { return calls.Load() == want })
		waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
	}
	past := time.Now().Add(-flowsRetry - time.Second)

	// generation 7 was built long ago; the store was wiped and rebuilt, so its generations
	// restart at 1
	flowsBuiltGen.Store("/repo", flowsStored{generation: 7, at: past})
	noteFlowsPending("symbolgraph", impact, pendingAt(1))
	settled(1)
	if v, _ := flowsBuiltGen.Load("/repo"); v.(flowsStored).generation != 1 {
		t.Fatalf("the entry is the last build's generation: %+v", v)
	}

	// generation 7's segment was rewritten at the same generation (or the core replaced)
	answerGen.Store(7)
	flowsBuiltGen.Store("/repo", flowsStored{generation: 7, at: past})
	noteFlowsPending("symbolgraph", impact, pendingAt(7))
	settled(2)

	// inside the window the guard still holds for the generation just stored
	noteFlowsPending("symbolgraph", impact, pendingAt(7))
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 2 {
		t.Fatalf("a late pending answer inside the window started a build: %d calls", n)
	}
}

// No build is repeated within a generation. A build that ran and stored nothing (the
// store did not open, the file was not written) is not asked again for that generation,
// even past flowsRetry; a newer generation builds. A stored failure
// (flows_unavailable:error) is an outcome like any other and leaves no failed entry. Only
// a refusal, where no build ran, is asked again.
func TestAFailedBuildIsNotRetriedWithinItsGeneration(t *testing.T) {
	var calls atomic.Int64
	var answer atomic.Value
	answer.Store("fail")
	replaceFlowsCall(t, func(ctx context.Context, root string) ([]byte, error) {
		calls.Add(1)
		switch answer.Load().(string) {
		case "fail":
			return nil, errors.New("index store: unable to open database file")
		case "refuse":
			return nil, budget.ErrOverloaded
		default:
			return []byte(`{"command":"flow-index","outcome":"flows_unavailable:error","generation":8}`), nil
		}
	})
	pendingAt := func(gen int) []byte {
		return []byte(`{"affected_flows":null,"epistemic":{"causes":{"flows_unavailable:pending":1}},"freshness":{"snapshot_generation":` + strconv.Itoa(gen) + `}}`)
	}
	impact := []string{"impact", "/repo", "ws", "X"}
	settled := func(want int64) {
		t.Helper()
		waitFor(t, "the build", 5*time.Second, func() bool { return calls.Load() == want })
		waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
	}
	pastWindow := func() { flowsLastTry.Store("/repo", time.Now().Add(-flowsRetry-time.Second)) }

	failed := flowsStats.failed.Load()
	noteFlowsPending("symbolgraph", impact, pendingAt(7))
	settled(1)
	if flowsStats.failed.Load() != failed+1 {
		t.Fatal("the failure is not counted")
	}
	pastWindow()
	noteFlowsPending("symbolgraph", impact, pendingAt(7))
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("a failed generation was built again past the retry window: %d calls", n)
	}

	// the next generation's build stores its failure as an outcome, which its readers
	// answer as flows_unavailable:error instead of pending
	answer.Store("stored")
	built := flowsStats.built.Load()
	noteFlowsPending("symbolgraph", impact, pendingAt(8))
	settled(2)
	if flowsStats.built.Load() != built+1 {
		t.Fatal("a stored failure is not counted as a stored outcome")
	}
	if _, ok := flowsFailedGen.Load("/repo"); ok {
		t.Fatal("a stored outcome leaves a failed entry behind")
	}

	// a refusal ran nothing, so the same generation is asked again past the window
	answer.Store("refuse")
	noteFlowsPending("symbolgraph", impact, pendingAt(9))
	settled(3)
	pastWindow()
	noteFlowsPending("symbolgraph", impact, pendingAt(9))
	settled(4)
}

// fakeFlowIndexCore is a core that answers `index flow-index` after waitMS, recording
// each run in a file, and fails everything else.
func fakeFlowIndexCore(t *testing.T, waitMS string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "fakecore.sh"), filepath.Join(dir, "runs")
	script := "#!/bin/sh\n" +
		`if [ "$1 $2" = "index flow-index" ]; then echo "$3" >> ` + log + "; sleep " + waitMS + "\n" +
		`printf '{"command":"flow-index","outcome":"built","flows":1}'; exit 0; fi` + "\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", bin)
	t.Setenv("XMUSTARD_CORE_WORKER", "")
	return bin, log
}

func runsOf(t *testing.T, log string) int {
	t.Helper()
	b, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// The build is `index flow-index <root>`, one-shot, inside the heavy slot under its own
// owner and declaration.
func TestTheFlowsBuildRunsOneShotInTheHeavySlot(t *testing.T) {
	g := quietGovernor(t, budget.GovernorConfig{})
	_, log := fakeFlowIndexCore(t, "0.3")
	var held budget.HeavySlotStatus
	done := make(chan []byte)
	go func() {
		out, err := runFlowIndex(context.Background(), "/repo")
		if err != nil {
			t.Error(err)
		}
		done <- out
	}()
	waitFor(t, "the slot", 5*time.Second, func() bool { held = g.Snapshot().HeavySlot; return held.Busy })
	out := <-done
	if held.Owner != flowsOwner || held.DeclaredBytes != heavyFlowsBytes {
		t.Fatalf("the build ran outside its admission: %+v", held)
	}
	if !strings.Contains(string(out), `"outcome":"built"`) || runsOf(t, log) != 1 {
		t.Fatalf("out %s, runs %d", out, runsOf(t, log))
	}
	if g.HeavyBusy() {
		t.Fatal("the slot is held past the build")
	}
	if owner, declared, ok := heavyCoreOp("index", []string{flowIndexSub, "/repo"}); !ok || owner != flowsOwner || declared != heavyFlowsBytes {
		t.Fatalf("index flow-index is not heavy work: %q %d %v", owner, declared, ok)
	}
	// no larger than `symbolgraph build`'s, so wherever that whole-repository pass can be
	// admitted, so can the flows build
	if heavyFlowsBytes > heavyBuildBytes {
		t.Fatalf("the flows build declares %d bytes, over symbolgraph build's %d", heavyFlowsBytes, heavyBuildBytes)
	}
}

// Optional work: with the slot busy, or the tree too full for the declaration, the build
// is refused at once, the worker is not asked for memory, nothing runs, and the root is
// not asked again within flowsRetry.
func TestFlowsBuildIsRefusedWithoutWaitingOrReclaimingAndBacksOff(t *testing.T) {
	_, log := fakeFlowIndexCore(t, "0")
	replaceFlowsCall(t, runFlowIndex)
	g := quietGovernor(t, budget.GovernorConfig{})
	release, err := g.AcquireHeavy(context.Background(), "index_build", 0)
	if err != nil {
		t.Fatal(err)
	}
	refused := flowsStats.refused.Load()
	start := time.Now()
	if got := buildFlows("/repo"); got != flowsRefused {
		t.Fatalf("a busy slot admitted the build: %v", got)
	}
	release()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the build waited %s for a busy slot", d)
	}
	if flowsStats.refused.Load() != refused+1 || runsOf(t, log) != 0 {
		t.Fatalf("a busy slot: refused %d, runs %d", flowsStats.refused.Load()-refused, runsOf(t, log))
	}

	full := quietGovernor(t, budget.GovernorConfig{
		SoftCeilingBytes: 120 << 20,
		Sampler: func() (budget.TreeSample, error) {
			return budget.TreeSample{At: time.Now(), Supported: true, Basis: "test", Processes: 2, RSSBytes: 100 << 20, SelfRSSBytes: 30 << 20}, nil
		},
	})
	var reclaims atomic.Int64
	full.Reserve(budget.Component{Name: "worker", Kind: "test", SteadyBytes: 1, Reclaim: func(budget.Pressure) <-chan struct{} {
		reclaims.Add(1)
		return nil
	}})
	if got := buildFlows("/repo"); got != flowsRefused {
		t.Fatalf("a full tree admitted the build: %v", got)
	}
	time.Sleep(50 * time.Millisecond) // a hot-path refusal asks on its own goroutine
	s := full.Snapshot()
	if flowsStats.refused.Load() != refused+2 || runsOf(t, log) != 0 {
		t.Fatalf("a full tree: refused %d, runs %d", flowsStats.refused.Load()-refused, runsOf(t, log))
	}
	if reclaims.Load() != 0 || s.Reclaim.Requests[budget.PressureHeavyAdmission] != 0 || s.HeavySlot.RefusedRSS != 1 {
		t.Fatalf("the refusal asked for memory: reclaims %d, heavy %+v reclaim %+v", reclaims.Load(), s.HeavySlot, s.Reclaim)
	}

	// through the pending answer: refused once, then not asked again within flowsRetry
	asked := flowsStats.asked.Load()
	noteFlowsPending("symbolgraph", []string{"impact", "/repo", "ws", "X"}, []byte(pendingImpact))
	waitFor(t, "the refused build", 5*time.Second, func() bool { return flowsStats.refused.Load() == refused+3 })
	waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight("/repo"))
	noteFlowsPending("symbolgraph", []string{"impact", "/repo", "ws", "X"}, []byte(pendingImpact))
	time.Sleep(50 * time.Millisecond)
	if n := flowsStats.asked.Load() - asked; n != 1 {
		t.Fatalf("a refused root was asked %d times within the retry interval, want 1", n)
	}
}

// The real core, worker off and on: the first upstream impact of a generation answers
// pending and starts the build, which stores the flow index; a later impact, in a
// one-shot core or the resident worker, counts the flows.
func TestAPendingImpactGetsItsFlowsBuiltWithAndWithoutTheWorker(t *testing.T) {
	core := realCore(t)
	for _, worker := range []string{"", "1"} {
		t.Run("worker="+worker, func(t *testing.T) {
			// a fixed small tree, so the admission does not depend on this machine
			quietGovernor(t, budget.GovernorConfig{})
			replaceFlowsCall(t, runFlowIndex)
			t.Setenv("XMUSTARD_CORE_BIN", core)
			t.Setenv("XMUSTARD_CORE_WORKER", worker)
			resetWorker()
			t.Cleanup(resetWorker)
			root, err := filepath.EvalSymlinks(gitFixture(t))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := RunIndex(ctx, "build", root); err != nil {
				t.Fatal(err)
			}
			built := flowsStats.built.Load()
			impact := func() map[string]any {
				t.Helper()
				out, err := RunSymbolgraph(ctx, "impact", root, "ws", "helperValue")
				if err != nil {
					t.Fatal(err)
				}
				var v map[string]any
				if err := json.Unmarshal(out, &v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			causes := func(v map[string]any) string {
				e, _ := v["epistemic"].(map[string]any)
				b, _ := json.Marshal(e["causes"])
				return string(b)
			}
			if first := impact(); !strings.Contains(causes(first), "flows_unavailable:pending") || first["affected_flows"] != nil {
				t.Fatalf("the first impact of a generation answers pending: affected_flows %v, causes %s", first["affected_flows"], causes(first))
			}
			waitFor(t, "the supervisor's flows build", 30*time.Second, func() bool { return flowsStats.built.Load() > built })
			waitFor(t, "the root to leave the builds in flight", 5*time.Second, notInFlight(root))
			v := impact()
			if _, ok := v["affected_flows"].([]any); !ok || strings.Contains(causes(v), "flows_unavailable") {
				t.Fatalf("after the build the flows are counted: affected_flows %v, causes %s", v["affected_flows"], causes(v))
			}
			if n := flowsStats.built.Load() - built; n != 1 {
				t.Fatalf("%d builds for one generation, want 1", n)
			}
		})
	}
}
