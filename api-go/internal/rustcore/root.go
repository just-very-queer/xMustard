package rustcore

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"xmustard/api-go/internal/budget"
)

const (
	// coreCallTimeout bounds a single Go→Rust bridge call so a hung child can't wedge
	// the HTTP/MCP handler indefinitely.
	coreCallTimeout = 120 * time.Second
	// maxCoreStdout caps the result buffer so a flooding child can't OOM the API
	// (large but finite — a graph/search result beyond this is itself a problem). Each
	// call lowers it to what the transient pool can admit (coreStdoutCap).
	maxCoreStdout = 64 << 20 // 64 MiB
	maxCoreStderr = 64 << 10 // 64 KiB
	// refusedExit is the core's exit code for a request it refused: a usage error, a
	// flag it does not take, or input that names nothing (a revision that names no
	// commit, a worktree that is not a checkout of the repository).
	refusedExit = 2
	// notFoundExit is the core's exit code for a path that is not in the tree at a
	// revision (explain-path --rev=). It is a 404, not a failure.
	notFoundExit = 4
	// maxRefusalText bounds a refusal's Reason.
	maxRefusalText = 512
)

// Refusal is a request a one-shot core refused (exit refusedExit): the caller's error,
// not a failure. Error() stays sanitized like every bridge error; Reason is the first
// line of the core's stderr, for a caller whose core refusals name only its own input
// (impact's scope= form) to pass on.
type Refusal struct {
	Sub, Reason string
}

func (r *Refusal) Error() string { return "rust-core " + r.Sub + " refused the request" }

// RevisionNotFound is a one-shot core's exit 4: the path is not in the tree at the
// revision the caller named. It is the caller's input (a 404), not a failure, and
// Reason is the first line of the core's stderr.
type RevisionNotFound struct {
	Sub, Reason string
}

func (r *RevisionNotFound) Error() string { return "rust-core " + r.Sub + " found no such path" }

// runCoreCtx is the single hardened bridge runner: binary-first resolution,
// context timeout, bounded stdout/stderr, full server-side logging on failure, and a
// SANITIZED error to the caller (no raw child stderr / host paths leaked; a refusal's
// Reason is kept apart, see Refusal). The rust
// bin parses args positionally (args.next()), not via a flag parser, so a
// `-`-leading query/path/seed is read literally — no `--` delimiter is required.
// The child is killed when the caller's ctx is cancelled or coreCallTimeout elapses,
// whichever comes first. With XMUSTARD_CORE_WORKER on, resident subcommands run on
// the resident worker instead (worker.go) under the same admission and deadlines. A
// cancelled worker request returns at once but keeps its child slot until the worker
// has ended it; a handler still running workerKillGrace later gets its worker retired
// and replaced.
//
// Admission: the child takes a slot from budget.Children, and its captured output is
// reserved against budget.TransientBytes in chunks BEFORE it is buffered. When ctx
// carries a request scope the reservation is held until the request finishes (through
// decode and response construction); otherwise it is released on return. A refused
// reservation kills the child and returns budget.ErrOverloaded. Whole-repository
// builds first take the governor's heavy slot (heavy.go). Every call counts in the health
// block's core_passes, and a result's pass counters are added to it (passes.go); a failed
// call has no result, so it counts as a call with nothing reported. An impact answer whose
// flow index is not stored yet starts that build in the background (flows.go).
func runCoreCtx(parent context.Context, sub string, args ...string) ([]byte, error) {
	out, err := runCoreUncounted(parent, sub, args...)
	notePasses(out)
	if err == nil {
		noteFlowsPending(sub, args, out)
	}
	return out, err
}

// runCoreUncounted is runCoreCtx before the result's pass counters are read.
func runCoreUncounted(parent context.Context, sub string, args ...string) ([]byte, error) {
	if residentOnly(parent) {
		if out, handled, err := runViaWorker(parent, sub, args); handled {
			return out, err
		}
		return nil, fmt.Errorf("rust-core %s: %w", sub, ErrNotResident)
	}
	heavyDone, err := acquireHeavyCore(parent, sub, args)
	if err != nil {
		return nil, err
	}
	if heavyDone != nil {
		defer heavyDone()
	}
	if out, handled, err := runViaWorker(parent, sub, args); handled {
		return out, err
	}
	if sub == watchSub {
		// the watcher lives in the worker: a one-shot core would only refuse the call
		return nil, fmt.Errorf("rust-core %s: %w", sub, errNoWorker)
	}
	release, err := budget.Children.Acquire(parent)
	if err != nil {
		return nil, fmt.Errorf("rust-core %s: %w", sub, err)
	}
	defer release()
	scope, owned := budget.ScopeFor(parent)
	if owned {
		defer scope.Close()
	}
	ctx, cancel := context.WithTimeout(parent, coreCallTimeout)
	defer cancel()
	cmd := coreCommandContext(ctx, sub, args...)
	cmd.WaitDelay = 2 * time.Second
	stdoutCap := coreStdoutCap(scope, !owned)
	out := budget.NewCaptureWriter(scope, stdoutCap)
	errb := budget.NewCaptureWriter(scope, maxCoreStderr)
	// first overflow/refusal cancels ctx, which kills the child (CommandContext)
	out.OnStop, errb.OnStop = cancel, cancel
	cmd.Stdout = out
	cmd.Stderr = errb
	runErr := runTracked(cmd)
	noteCoreSpawn(cmd)
	// Reap any descendant the child left in its group (normal exit included): the
	// owned tree ends with the call.
	KillProcessTree(cmd)
	if out.Refused() || errb.Refused() {
		log.Printf("rust-core %s: output refused by transient budget after %d bytes", sub, out.Len())
		return nil, fmt.Errorf("rust-core %s: %w", sub, budget.ErrOverloaded)
	}
	if out.Over() {
		log.Printf("rust-core %s: stdout exceeded %d bytes (dropped)", sub, stdoutCap)
		return nil, fmt.Errorf("rust-core %s: output too large", sub)
	}
	if runErr != nil {
		log.Printf("rust-core %s failed: %v: %s", sub, runErr, errb.String())
		if parent.Err() != nil {
			return nil, fmt.Errorf("rust-core %s: %w", sub, parent.Err())
		}
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("rust-core %s timed out", sub)
		}
		var exit *exec.ExitError
		if errors.As(runErr, &exit) && exit.ExitCode() == refusedExit {
			return nil, &Refusal{Sub: sub, Reason: refusalText(errb.String())}
		}
		if errors.As(runErr, &exit) && exit.ExitCode() == notFoundExit {
			// a path that is not in the tree at a revision: the caller's own input, so
			// a 404 rather than a 500, and the reason names the path and the revision
			return nil, &RevisionNotFound{Sub: sub, Reason: refusalText(errb.String())}
		}
		return nil, fmt.Errorf("rust-core %s failed", sub)
	}
	// Without a request scope (owned), the reservation ends when this call returns;
	// with one, it is held until the request's response has been written, and the
	// caller's decode and response construction (about two more copies of the output)
	// are admitted now, before they are allocated.
	if !owned {
		if err := scope.Acquire(2 * int64(out.Len())); err != nil {
			if errors.Is(err, budget.ErrTooLarge) { // this request can never hold it
				return nil, fmt.Errorf("rust-core %s: output too large", sub)
			}
			return nil, fmt.Errorf("rust-core %s: %w", sub, budget.ErrOverloaded)
		}
	}
	return out.Bytes(), nil
}

// refusalText is the first line of a refusal's stderr, bounded.
func refusalText(stderr string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	if len(line) > maxRefusalText {
		line = line[:maxRefusalText] + "…"
	}
	return line
}

// runBoundedCmd runs an already-built rust-core command with BOUNDED stdout/stderr
// capture (maxCoreStdout lowered to the pool less stderr / 64 KiB), for the few bridge helpers
// that must keep their own command + timeout construction (e.g. managed/verification
// commands whose own timeout exceeds coreCallTimeout). It takes a helper-child slot and
// reserves captured bytes against the shared pool as they arrive; a refused
// reservation returns budget.ErrOverloaded (over=false). It returns the captured
// stdout, the (bounded) stderr for error context, whether stdout overflowed the cap,
// and the raw run error so callers can inspect exit codes.
func runBoundedCmd(cmd *exec.Cmd) (stdout []byte, stderr string, over bool, err error) {
	release, aerr := budget.Children.Acquire(context.Background())
	if aerr != nil {
		return nil, "", false, aerr
	}
	defer release()
	scope := budget.NewScope(nil)
	defer scope.Close()
	out := budget.NewCaptureWriter(scope, coreStdoutCap(scope, false))
	errb := budget.NewCaptureWriter(scope, maxCoreStderr)
	// first overflow/refusal kills the child (and its process group when it has one)
	out.OnStop = func() { KillProcessTree(cmd) }
	errb.OnStop = out.OnStop
	cmd.Stdout = out
	cmd.Stderr = errb
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
	if cmd.SysProcAttr == nil {
		isolateProcessGroup(cmd)
	}
	err = runTracked(cmd)
	noteCoreSpawn(cmd)
	KillProcessTree(cmd)
	if out.Refused() || errb.Refused() {
		return nil, errb.String(), false, budget.ErrOverloaded
	}
	return out.Bytes(), errb.String(), out.Over(), err
}

func rustCoreDir() string {
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		return "../rust-core"
	}
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "rust-core"))
}

// coreCommand builds a command to run the rust core for one subcommand. It
// prefers the prebuilt release binary (fast) and falls back to `cargo run`
// (debug) when it is not present — so heavy commands like symbolgraph/search
// stay responsive in production.
// coreInvocation resolves how to invoke the rust core for one subcommand,
// binary-first: an explicit XMUSTARD_CORE_BIN, then a `xmustard-core` on PATH, then
// the source-relative release binary, and only as a last resort `cargo run` (which
// requires the source tree + Cargo at runtime and is wrong for an installed,
// no-Docker deployment — XM-NEW-016). It returns the program, full argv, and the
// working dir ("" = inherit).
func coreInvocation(sub string, args ...string) (name string, full []string, dir string) {
	if bin := strings.TrimSpace(os.Getenv("XMUSTARD_CORE_BIN")); bin != "" {
		return bin, append([]string{sub}, args...), ""
	}
	if bin, err := exec.LookPath("xmustard-core"); err == nil {
		return bin, append([]string{sub}, args...), ""
	}
	d := rustCoreDir()
	bin := filepath.Join(d, "target", "release", "xmustard-core")
	if info, err := os.Stat(bin); err == nil && !info.IsDir() {
		return bin, append([]string{sub}, args...), d
	}
	return "cargo", append([]string{"run", "--quiet", "--bin", "xmustard-core", "--", sub}, args...), d
}

func coreCommand(sub string, args ...string) *exec.Cmd {
	name, full, dir := coreInvocation(sub, args...)
	cmd := exec.Command(name, full...)
	cmd.Dir = dir
	return cmd
}

// coreCommandContext is coreCommand with a context, so callers can bound a hung
// child with a deadline (and route every Rust invocation through one binary-first
// resolver instead of hard-coding `cargo run`).
func coreCommandContext(ctx context.Context, sub string, args ...string) *exec.Cmd {
	name, full, dir := coreInvocation(sub, args...)
	cmd := exec.CommandContext(ctx, name, full...)
	cmd.Dir = dir
	cmd.Env = coreChildEnv(sub) // nil (inherit) except for the Linux glibc allocator settings
	IsolateProcessTree(cmd)
	return cmd
}
