package rustcore

import (
	"os"
	"os/exec"
	"runtime"
	"strings"

	"xmustard/api-go/internal/budget"
)

// Budget hooks for bridge children (PAR-EVAL-04, PAR-RT-04, PAR-RT-05). They live here,
// not in children.go, so the generic tracking there (TrackChild, startTracked) stays
// free of accounting: each spawn is counted where its kind is known.

// noteCoreSpawn counts cmd as a rust-core spawn when it actually started (a missing
// binary starts nothing).
func noteCoreSpawn(cmd *exec.Cmd) {
	if cmd.Process != nil {
		budget.NoteSpawn(budget.SpawnCore)
	}
}

// childEnv is budget.ChildEnv; a variable so tests can supply the Linux answer on any
// platform.
var childEnv = budget.ChildEnv

// coreChildEnv is the environment for a rust-core child running sub: nil (inherit)
// unless budget.ChildEnv adds the Linux allocator cap. Subcommands that run external
// programs never get it: a `run-*` child's environment is the core's own policy
// (rust-core/src/childenv.rs, WS-21B), which builds it explicitly instead of inheriting
// the core's, and a live LSP session or the operator's verification and managed
// commands are external processes (PARITY_REQUIREMENTS §7.6) that must run in the
// operator's environment. A Go-side cap on the core process says nothing about what the
// core starts.
//
// The resident worker (serve) gets one arena instead of the default cap of two: its
// queries run on a thread pool, and each arena kept its own high-water of query
// transients. On Linux at 100k symbols the resident index measured +14.2 MiB over base
// with two arenas and +10.6 MiB with one (WS-14). An operator's MALLOC_ARENA_MAX
// always wins, because childEnv then returns nil.
//
// The resident worker also gets a fixed mmap threshold (serveMmapThreshold).
func coreChildEnv(sub string) []string {
	if runsExternalPrograms(sub) {
		return nil
	}
	env := childEnv()
	if sub == "serve" {
		for i, kv := range env {
			if strings.HasPrefix(kv, "MALLOC_ARENA_MAX=") {
				env[i] = "MALLOC_ARENA_MAX=1"
			}
		}
		env = withServeMmapThreshold(env, runtime.GOOS, os.Environ)
	}
	return env
}

// serveMmapThreshold is the resident worker's fixed glibc mmap threshold: glibc's own
// starting value, 128 KiB, held there.
//
// glibc serves an allocation at or above the threshold with its own mmap and returns it
// to the system on free, but by default it raises the threshold to the size of each
// mmapped block it frees. A snapshot swap frees the old generation's large tables, so the
// threshold climbed past them and the next generation's tables, and the larger query
// transients, came from the heap, whose freed memory stays dirty in the arena. The
// service's RSS after a swap then landed in one of two places run to run, and the
// 100k-symbol line (15 MiB, sequential, release) failed on the upper one. Setting the
// threshold explicitly turns the adjustment off. On the Linux build box, eight release
// runs each: after-swap RSS +10.8 to +11.3 MiB (was +11.4 to +15.1), steady +10.6 to
// +11.0 (was +13.0 to +13.3), overlapping after-swap dirty +8.6 to +9.4 (was +8.9 to
// +15.3); see docs/benchmarks/2026-09-26-ws14-resident-index.md.
const serveMmapThreshold = "131072"

// The resident worker's own Git children inherit the setting, as they already inherit the
// arena cap. They are the core's tools, not operator or repository programs: run-* and
// lsp-* stay one-shot and never get it, and the core builds a verification or managed
// command's environment itself (rust-core/src/childenv.rs).
//
// The RSS tests that start serve (rust-core/tests/index_query.rs, search_hybrid.rs) and
// scripts/bench/ws35_impact_rss.py set the same value as a literal; change them together.
//
// withServeMmapThreshold adds MALLOC_MMAP_THRESHOLD_ on Linux unless the operator set
// it. env is coreChildEnv's environment so far; nil means inherit, which is the case when
// the operator chose MALLOC_ARENA_MAX, so the threshold is then added to the inherited
// environment as it stands and the operator's arena setting is kept.
func withServeMmapThreshold(env []string, goos string, environ func() []string) []string {
	if goos != "linux" {
		return env
	}
	base := env
	if base == nil {
		base = environ()
	}
	for _, kv := range base {
		if strings.HasPrefix(kv, "MALLOC_MMAP_THRESHOLD_=") {
			return env
		}
	}
	return append(base[:len(base):len(base)], "MALLOC_MMAP_THRESHOLD_="+serveMmapThreshold)
}

// runsExternalPrograms reports the subcommands that start programs outside xMustard:
// live LSP sessions (lsp-*) and verification and managed commands (run-*).
func runsExternalPrograms(sub string) bool {
	return strings.HasPrefix(sub, "lsp-") || strings.HasPrefix(sub, "run-")
}

// requestReplyHeadroom is left in the pool after a request-scoped call's output and its
// two decode copies, for the response built from it (the evidence envelope holds two
// copies of a projection of at most 1 MiB); a quarter of a smaller pool.
const requestReplyHeadroom = 3 << 20

// coreStdoutCap is one call's stdout cap: maxCoreStdout, lowered to what the scope's
// pool could ever admit, so output that can never be held takes the permanent "output
// too large" path instead of a retryable overload. A request-scoped call holds its
// output plus two more copies until the response is written, so it gets a third of the
// pool after stderr and reply headroom; a call that owns its scope gets the pool less
// stderr.
func coreStdoutCap(scope *budget.Scope, requestScoped bool) int {
	limit := int64(maxCoreStdout)
	if pool := scope.PoolMax(); pool > 0 {
		room := pool - maxCoreStderr
		if requestScoped {
			room = (room - min(requestReplyHeadroom, pool/4)) / 3
		}
		limit = min(limit, max(room, 0))
	}
	return int(limit)
}
