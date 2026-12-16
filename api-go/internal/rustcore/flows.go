package rustcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xmustard/api-go/internal/budget"
)

// The flows build, orchestrator side (C-FLOWS). impact names the execution flows a
// change touches from a flow index stored beside the code index's graph segment, one per
// generation. Building it is a whole-repository pass (the call graph and the areas
// propagation over it), so no query runs it: a query that finds no stored index answers
// with the cause `flows_unavailable:pending`, resident worker or one-shot alike. Seeing
// that cause in a `symbolgraph impact` or `changes` answer, the supervisor runs the build
// here: `index flow-index <root>`, one-shot, inside the heavy slot with the build's
// measured peak as the declaration (heavyCoreOps). The process stores the index and exits,
// so its transient leaves with it, and every later query of that generation, in the worker
// or in a one-shot core, reads the stored index.
//
// The build is optional work. It never waits for a busy slot (an index build usually means
// a new generation, whose own queries ask again), and refused for memory at admission it
// does not ask the worker to give memory back (no foreground state is dropped to admit
// it). Once admitted it is sampled like any heavy work: a sample that finds the tree over
// the soft ceiling while the build runs (a peak past its declaration, or foreground load
// beside it) asks the reclaimable components for memory as it always does, which can
// retire the resident worker. The declaration is set from the measured peak so that an
// admitted build does not reach the ceiling by itself; the pressure response stays the
// tree's safety net and optional work does not switch it off.
//
// No build is repeated within a generation. A build that ran stores its outcome, a budget
// bound or a failure that repeats on the segment (its store disagrees with it) included,
// and every later query of the generation reads it. A build that ran but could not finish a
// read or store its outcome (the store did not open, a read failed with I/O or a busy
// store, the file was not written, the call timed out) stores nothing and exits non-zero:
// it is not asked again for that generation either, so its queries keep answering pending
// until the next generation, and a restarted API asks again. Only an admission the heavy slot refused, where no
// build ran, is asked again by a later pending answer, at most once per flowsRetry.

const (
	flowIndexSub = "flow-index"
	flowsOwner   = "rust:index/" + flowIndexSub
	// heavyFlowsBytes declares `index flow-index` at its measured peak rounded up. The
	// index envelope caps a store at 100k symbols and the build refuses a resolved call
	// graph past 300k records before allocating it (flows_unavailable:size, rust-core
	// flows::MAX_PROJECTED_RECORDS), so the densest build it admits is the 100k-symbol
	// store at three resolved calls per symbol. The release binary on the Linux build box
	// (three runs each, 2026-12-15, again 2026-12-16) peaked at 32.0-32.6 MiB RSS
	// (21.6-21.8 MiB dirty) on the resident test's store (two calls per symbol, 200 flows,
	// 10,200 membership rows, 3,437,831 build steps) and at 33.7-34.3 MiB RSS (23.3-23.5
	// MiB dirty) at three calls per symbol; five per symbol is refused at 12.5-12.7 MiB.
	// On real repositories the build peaks lower: 17.3 MiB RSS on pi-mono, 17.7 on cline. rust-core/tests/index_query.rs
	// flows_build_on_a_100k_symbol_store_stays_within_its_line and flows_build_on_a_call_
	// denser_100k_symbol_store_stays_within_its_line hold the build to this figure in
	// make check-rss-lines.
	heavyFlowsBytes int64 = 36 << 20
	// flowsBuildTimeout bounds the build call. The core's own time net is 5 s (the
	// build answers flows_unavailable:time and stores it); this covers the store's open
	// and write around it.
	flowsBuildTimeout = 30 * time.Second
	// flowsRetry is how soon a root whose build the heavy slot refused may be asked again,
	// and how long a pending answer that names no generation is held after a build.
	flowsRetry = 10 * time.Second
	// flowsPendingCause is the cause an impact answer carries in epistemic.causes (a
	// changes answer in affected.epistemic.causes) while its generation's flow index is
	// not stored yet (rust-core flows::Unavailable::Pending).
	flowsPendingCause = "flows_unavailable:pending"
)

// flowsInFlight holds the roots whose build is running, so a second ask is dropped.
var flowsInFlight sync.Map

// flowsLastTry holds, per root, when its last build that did not store an index ended.
var flowsLastTry sync.Map

// flowsFailedGen holds, per root, the generation whose build ran and failed without storing
// an outcome (an int64). A pending answer of that generation starts no second build: there
// is no retry within a generation.
var flowsFailedGen sync.Map

// flowsBuiltGen holds, per root, the generation the last build stored an outcome for and
// when (a flowsStored). An answer computed as pending just before that build stored its
// file can reach noteFlowsPending after the build has left flowsInFlight; its generation is
// then no newer than this one, and it starts nothing.
//
// The guard holds for flowsRetry after the store only, because the race it closes is that
// short. The stored file is keyed by the graph segment and the core's version, not by the
// generation number, so a later pending answer of the same or an older generation can be
// real: a segment rewritten at the same generation (one that no longer opened, say after a
// format bump), a core binary replaced under a running API (its reader refuses the other
// version's file), or a store wiped and rebuilt, whose generations restart at 1. Each of
// those builds again once the window has passed; a build that finds its file stored and
// readable reuses it and costs one short process.
var flowsBuiltGen sync.Map

// flowsStored is one root's entry in flowsBuiltGen.
type flowsStored struct {
	generation int64
	at         time.Time
}

// flowsStats counts what the supervisor did with pending answers; health reports it.
var flowsStats struct {
	asked, built, refused, failed atomic.Int64
}

// FlowsBuildStats is the flows build block of the health payload.
type FlowsBuildStats struct {
	// Asked counts builds started for a pending answer; Built those that stored an index
	// (or a budget outcome); Refused those the heavy slot did not admit; Failed the rest.
	Asked   int64 `json:"asked"`
	Built   int64 `json:"built"`
	Refused int64 `json:"refused"`
	Failed  int64 `json:"failed"`
}

// FlowsBuilds reports the flows builds this process ran.
func FlowsBuilds() FlowsBuildStats {
	return FlowsBuildStats{
		Asked:   flowsStats.asked.Load(),
		Built:   flowsStats.built.Load(),
		Refused: flowsStats.refused.Load(),
		Failed:  flowsStats.failed.Load(),
	}
}

// flowsCall runs the build; tests replace it. Set in init: runCoreCtx reaches back here
// through noteFlowsPending, which a package-level initializer cannot refer to.
var flowsCall func(ctx context.Context, root string) ([]byte, error)

func init() { flowsCall = runFlowIndex }

// runFlowIndex runs `index flow-index <root>`: one-shot (index is never resident), in the
// heavy slot as optional work.
func runFlowIndex(ctx context.Context, root string) ([]byte, error) {
	ctx = budget.WithoutReclaim(budget.WithoutHeavyWait(ctx))
	return runCoreCtx(ctx, "index", flowIndexSub, root)
}

// noteFlowsPending starts root's flows build when out, a `symbolgraph impact` or
// `changes` answer, says its generation's flow index is not stored yet.
func noteFlowsPending(sub string, args []string, out []byte) {
	if sub != "symbolgraph" || len(args) == 0 || (args[0] != "impact" && args[0] != "changes") {
		return
	}
	pending, generation := flowsPending(out)
	if !pending {
		return
	}
	// the root is the first positional argument after the flags
	for _, a := range args[1:] {
		if !strings.HasPrefix(a, "--") {
			flowsDue(a, generation)
			return
		}
	}
}

// flowsCauses is an epistemic envelope's causes, by name.
type flowsCauses struct {
	Causes map[string]json.RawMessage `json:"causes"`
}

// flowsAnswer is the part of an impact or changes answer the supervisor reads.
type flowsAnswer struct {
	Epistemic flowsCauses `json:"epistemic"`
	Affected  *struct {
		Epistemic flowsCauses `json:"epistemic"`
	} `json:"affected"`
	Freshness struct {
		SnapshotGeneration int64 `json:"snapshot_generation"`
	} `json:"freshness"`
}

// flowsPending reports whether out carries the pending cause as a cause: a key of
// epistemic.causes, or of affected.epistemic.causes for a changes answer. It also returns
// the generation that answered, 0 when the answer does not say.
func flowsPending(out []byte) (bool, int64) {
	// most answers never name the cause: skip decoding them
	if !bytes.Contains(out, []byte(`"`+flowsPendingCause+`"`)) {
		return false, 0
	}
	var a flowsAnswer
	if json.Unmarshal(out, &a) != nil {
		return false, 0
	}
	_, pending := a.Epistemic.Causes[flowsPendingCause]
	if a.Affected != nil {
		if _, nested := a.Affected.Epistemic.Causes[flowsPendingCause]; nested {
			pending = true
		}
	}
	return pending, a.Freshness.SnapshotGeneration
}

// flowsDue starts root's flows build on its own goroutine, unless one is running, a build
// of generation already failed, the last one for root was refused or failed within
// flowsRetry, or within flowsRetry a build stored an outcome for generation or a newer one.
// An answer that named no generation (generation <= 0) is held by the window alone: it
// cannot be told from a late answer.
func flowsDue(root string, generation int64) {
	if v, ok := flowsFailedGen.Load(root); ok && generation > 0 && v.(int64) == generation {
		return
	}
	if at, ok := flowsLastTry.Load(root); ok && time.Since(at.(time.Time)) < flowsRetry {
		return
	}
	if v, ok := flowsBuiltGen.Load(root); ok {
		built := v.(flowsStored)
		if (generation <= 0 || built.generation >= generation) && time.Since(built.at) < flowsRetry {
			return
		}
	}
	if _, busy := flowsInFlight.LoadOrStore(root, struct{}{}); busy {
		return
	}
	flowsStats.asked.Add(1)
	go func() {
		defer flowsInFlight.Delete(root)
		switch buildFlows(root) {
		case flowsStoredOutcome:
			flowsLastTry.Delete(root)
			flowsFailedGen.Delete(root)
		case flowsFailed:
			flowsLastTry.Store(root, time.Now())
			if generation > 0 {
				flowsFailedGen.Store(root, generation)
			}
		default:
			flowsLastTry.Store(root, time.Now())
		}
	}()
}

// flowsResult is what one flows build came to.
type flowsResult int

const (
	// flowsStoredOutcome: the build stored an outcome (an index, a budget bound or a
	// failure), which every later query of the generation reads.
	flowsStoredOutcome flowsResult = iota
	// flowsRefused: the heavy slot did not admit it, so no build ran.
	flowsRefused
	// flowsFailed: the build ran and stored nothing.
	flowsFailed
)

// buildFlows runs one flows build for root and reports what it came to.
func buildFlows(root string) flowsResult {
	ctx, cancel := context.WithTimeout(context.Background(), flowsBuildTimeout)
	defer cancel()
	out, err := flowsCall(ctx, root)
	if err != nil {
		if refusedForBudget(err) {
			flowsStats.refused.Add(1)
			log.Printf("rust-core flows build: not admitted: %v", err)
			return flowsRefused
		}
		flowsStats.failed.Add(1)
		log.Printf("rust-core flows build: %v", err)
		return flowsFailed
	}
	var r struct {
		Outcome    string `json:"outcome"`
		Generation int64  `json:"generation"`
	}
	if json.Unmarshal(out, &r) != nil || (r.Outcome != "built" && !strings.HasPrefix(r.Outcome, "flows_unavailable:")) {
		flowsStats.failed.Add(1)
		log.Printf("rust-core flows build: %.200s", out)
		return flowsFailed
	}
	// a build that ran out of its budget or failed on its segment stored that outcome too:
	// the generation answers it instead of pending, so it is not asked for again. The entry
	// is this build's, even when an earlier one stored a higher generation (a store rebuilt
	// from 1).
	flowsBuiltGen.Store(root, flowsStored{generation: r.Generation, at: time.Now()})
	flowsStats.built.Add(1)
	return flowsStoredOutcome
}

// refusedForBudget reports whether err is the heavy slot's refusal (busy, or the tree too
// full for the declaration) rather than a failed build.
func refusedForBudget(err error) bool {
	return errors.Is(err, budget.ErrOverloaded) || errors.Is(err, budget.ErrTooLarge)
}
