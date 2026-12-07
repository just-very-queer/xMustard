package review

// Review-run orchestration (WS-N11). A review of a change is partitioned at
// deterministic boundaries — whole diff sections, packed in diff order under a byte
// and line budget, so the same diff bytes always give the same chunks — and each
// chunk runs through a caller-supplied step, sequentially.
//
// A chunk's error is classified, never guessed from its text:
//   - ErrTransient marks a fallback-eligible failure. It is the only retryable class,
//     and it is retried under a fixed attempt cap and a bounded backoff (OQ-N11:
//     one bounded retry by default), honoring cancellation.
//   - ErrCannotFit marks input that cannot fit the review budget. It is terminal and
//     attempted once; it is never retried.
//   - any other error is terminal and never retried.
//
// The chunks that succeeded are published (their outputs are part of the result)
// beside a list of the failed chunk ids and reasons, and the run's verdict is
// complete only when no chunk failed: partial output never reads as a clean run.
// The orchestration is sequential and adds no process or worker, so it owes no
// budget gate, and it is additive: no existing synchronous path retries by default.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Chunk error classes. Wrap these with fmt.Errorf("...: %w", ...) from a Step.
var (
	// ErrTransient marks a fallback-eligible chunk failure: the only class that is
	// retried, and only under Policy.Attempts.
	ErrTransient = errors.New("review chunk failed transiently")
	// ErrCannotFit marks a chunk whose input cannot fit the review budget: terminal,
	// attempted once and never retried (pr-agent's FallbackEligibleError's opposite).
	ErrCannotFit = errors.New("review chunk cannot fit the review budget")
)

// ErrNoChunks: a run over an empty change has nothing to review and no verdict.
var ErrNoChunks = errors.New("review run has no chunks")

// Chunk bounds and retry defaults (OQ-N11: one bounded retry for explicit transient
// classes, with cancellation and backoff).
const (
	DefaultChunkBytes = 256 << 10 // one chunk's diff text
	DefaultChunkLines = 4096      // one chunk's lines

	DefaultChunkAttempts = 2 // one attempt and one bounded retry
	MaxChunkAttempts     = 4 // a caller cannot raise the cap into an unbounded loop

	DefaultChunkBackoff = 250 * time.Millisecond
	MaxChunkBackoff     = 2 * time.Second

	maxRunReason = 256 // a failure reason as the result reports it
)

// A run's verdict. A run with any failed chunk is failed, never complete.
const (
	RunComplete = "complete"
	RunFailed   = "failed"
)

// Failure statuses. They are the closed vocabulary of a ChunkFailure.
const (
	FailureTransient = "transient"  // retried to the attempt cap and still failed
	FailureCannotFit = "cannot_fit" // terminal; attempted once, never retried
	FailureFailed    = "failed"     // terminal; the step's own failure
	FailureCancelled = "cancelled"  // not run, or stopped, because the context ended
)

// Chunk is one deterministic unit of review work: the diff sections packed into it
// (Text), the change's files those sections name (Paths), and their size. ID is the
// chunk's ordinal in diff order; Digest is the SHA-256 of Text, so work keyed on the
// chunk follows its content rather than an ordinal that an earlier file's edit moves.
type Chunk struct {
	ID     string   `json:"id"`
	Index  int      `json:"index"`
	Paths  []string `json:"paths"`
	Bytes  int      `json:"bytes"`
	Lines  int      `json:"lines"`
	Digest string   `json:"digest"`
	Text   string   `json:"-"` // the chunk's diff text, as SplitDiff renders it
}

// Limits bound one chunk. A zero field takes its default.
type Limits struct {
	Bytes int
	Lines int
}

func (l Limits) withDefaults() Limits {
	if l.Bytes <= 0 {
		l.Bytes = DefaultChunkBytes
	}
	if l.Lines <= 0 {
		l.Lines = DefaultChunkLines
	}
	return l
}

// Partition splits diff text (a git diff, as SplitDiff reads it) at whole-file
// boundaries: sections are packed in diff order into chunks no larger than limits,
// so a file is never split across chunks, and a single section over a limit is a
// chunk of its own. The same text and limits always give the same chunks, with the
// same ids. An empty text has no chunks.
func Partition(text string, limits Limits) []Chunk {
	limits = limits.withDefaults()
	var (
		chunks []Chunk
		cur    []Section
	)
	flush := func() {
		if len(cur) == 0 {
			return
		}
		c := chunkOf(len(chunks), cur)
		chunks = append(chunks, c)
		cur = nil
	}
	var curBytes, curLines int
	for _, s := range SplitDiff(text) {
		b, n := len(s.Diff), countLines(s.Diff)
		if len(cur) > 0 && (curBytes+b > limits.Bytes || curLines+n > limits.Lines) {
			flush()
			curBytes, curLines = 0, 0
		}
		cur = append(cur, s)
		curBytes, curLines = curBytes+b, curLines+n
	}
	flush()
	return chunks
}

// chunkOf renders one chunk from its sections, in diff order.
func chunkOf(index int, sections []Section) Chunk {
	var sb strings.Builder
	paths := make([]string, 0, len(sections))
	for _, s := range sections {
		sb.WriteString(s.Diff)
		p := s.NewPath
		if p == "" {
			p = s.OldPath
		}
		if p != "" {
			paths = append(paths, p)
		}
	}
	text := sb.String()
	sum := sha256.Sum256([]byte(text))
	return Chunk{ID: fmt.Sprintf("chunk-%d", index+1), Index: index, Paths: paths, Bytes: len(text),
		Lines: countLines(text), Digest: hex.EncodeToString(sum[:]), Text: text}
}

// countLines counts a text's lines, a last line without a line break included.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// Step runs one chunk and returns its output. Wrap ErrTransient for a failure the
// run may retry and ErrCannotFit for input that cannot fit; any other error is
// terminal. A cancelled context is the run's cancellation, not a chunk failure.
type Step[T any] func(ctx context.Context, chunk Chunk) (T, error)

// Policy is the retry policy of a run. Its zero value is the OQ-N11 default: two
// attempts (one bounded retry), a 250 ms backoff that doubles between retries up to
// 2 s, and a real timer. Attempts is clamped to [1, MaxChunkAttempts], so a caller
// cannot turn the retry into an unbounded loop. Sleep is for tests.
type Policy struct {
	Attempts   int
	Backoff    time.Duration
	MaxBackoff time.Duration
	Sleep      func(ctx context.Context, d time.Duration) error
}

func (p Policy) withDefaults() Policy {
	if p.Attempts <= 0 {
		p.Attempts = DefaultChunkAttempts
	}
	p.Attempts = min(p.Attempts, MaxChunkAttempts)
	if p.Backoff <= 0 {
		p.Backoff = DefaultChunkBackoff
	}
	// The cap holds from above whatever the caller passes, so no retry waits longer
	// than MaxChunkBackoff ("doubling backoff bounded at 2 s" is the contract).
	if p.Backoff > MaxChunkBackoff {
		p.Backoff = MaxChunkBackoff
	}
	// Both bounds are clamped from above, so MaxBackoff >= Backoff holds after this.
	if p.MaxBackoff <= 0 || p.MaxBackoff > MaxChunkBackoff {
		p.MaxBackoff = MaxChunkBackoff
	}
	return p
}

// backoffFor is the wait before the retry that follows retry failed attempts, the
// first at Backoff and each later one doubled, never over MaxBackoff.
func (p Policy) backoffFor(retry int) time.Duration {
	d := p.Backoff
	for i := 1; i < retry; i++ {
		if d > p.MaxBackoff/2 {
			return p.MaxBackoff
		}
		d *= 2
	}
	return min(d, p.MaxBackoff)
}

// wait sleeps before a retry, stopping when the context ends.
func (p Policy) wait(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ChunkResult is one chunk that succeeded, with the step's output and the attempts
// it took (2 when a transient failure was retried).
type ChunkResult[T any] struct {
	Chunk    Chunk `json:"chunk"`
	Output   T     `json:"output"`
	Attempts int   `json:"attempts"`
}

// ChunkFailure is one chunk that did not succeed: its id and paths, the failure
// status, the attempts made, and the reason (the error's text, bounded). Err keeps
// the error for errors.Is; it is not serialized.
type ChunkFailure struct {
	ID       string   `json:"id"`
	Paths    []string `json:"paths"`
	Status   string   `json:"status"`
	Attempts int      `json:"attempts"`
	Reason   string   `json:"reason"`
	Err      error    `json:"-"`
}

// RunResult is one run: the chunks that succeeded, the chunks that failed, and the
// verdict. A run is complete only when no chunk failed.
type RunResult[T any] struct {
	Chunks    []ChunkResult[T] `json:"chunks"`
	Failed    []ChunkFailure   `json:"failed_chunks"`
	Verdict   string           `json:"verdict"`
	Cancelled bool             `json:"cancelled,omitempty"`
}

// Complete reports whether the run is complete, that is, no chunk failed.
func (r RunResult[T]) Complete() bool { return r.Verdict == RunComplete }

// Run reviews chunks sequentially through step under policy. Chunk failures are
// data in the result, not an error: successful siblings are always published. The
// returned error is non-nil for a run that cannot start (no chunks or no step) and
// for cancellation, with the partial result: chunks not started are listed as
// cancelled. Chunks that failed keep the verdict failed.
func Run[T any](ctx context.Context, chunks []Chunk, policy Policy, step Step[T]) (RunResult[T], error) {
	if step == nil {
		return RunResult[T]{}, errors.New("review run: no chunk step")
	}
	if len(chunks) == 0 {
		return RunResult[T]{}, ErrNoChunks
	}
	p := policy.withDefaults()
	res := RunResult[T]{Verdict: RunComplete}
	var cancelErr error
	for _, c := range chunks {
		if cancelErr == nil {
			cancelErr = ctx.Err()
		}
		if cancelErr != nil {
			res.Failed = append(res.Failed, failureOf(c, FailureCancelled, 0, cancelErr))
			continue
		}
		out, err := runChunk(ctx, c, p, step)
		switch {
		case err == nil:
			res.Chunks = append(res.Chunks, out)
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			cancelErr = err
			res.Failed = append(res.Failed, failureOf(c, FailureCancelled, out.Attempts, err))
		case errors.Is(err, ErrCannotFit):
			res.Failed = append(res.Failed, failureOf(c, FailureCannotFit, out.Attempts, err))
		case errors.Is(err, ErrTransient):
			res.Failed = append(res.Failed, failureOf(c, FailureTransient, out.Attempts, err))
		default:
			res.Failed = append(res.Failed, failureOf(c, FailureFailed, out.Attempts, err))
		}
	}
	if len(res.Failed) > 0 {
		res.Verdict = RunFailed
	}
	if cancelErr != nil {
		res.Cancelled = true
		return res, cancelErr
	}
	return res, nil
}

// runChunk runs one chunk and returns its result or its error. The error is the
// step's last one, so the caller keeps errors.Is.
func runChunk[T any](ctx context.Context, c Chunk, p Policy, step Step[T]) (ChunkResult[T], error) {
	var zero T
	for attempt := 1; attempt <= p.Attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return ChunkResult[T]{Chunk: c, Output: zero, Attempts: attempt - 1}, err
		}
		out, err := step(ctx, c)
		if err == nil {
			return ChunkResult[T]{Chunk: c, Output: out, Attempts: attempt}, nil
		}
		switch {
		case errors.Is(err, ErrCannotFit):
			return ChunkResult[T]{Chunk: c, Output: zero, Attempts: attempt}, err
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			return ChunkResult[T]{Chunk: c, Output: zero, Attempts: attempt}, err
		case errors.Is(err, ErrTransient) && attempt < p.Attempts:
			if err := p.wait(ctx, p.backoffFor(attempt)); err != nil {
				return ChunkResult[T]{Chunk: c, Output: zero, Attempts: attempt}, err
			}
			continue
		default:
			return ChunkResult[T]{Chunk: c, Output: zero, Attempts: attempt}, err
		}
	}
	// Unreachable: the last attempt returns through one of the cases above. The
	// typed error keeps a future edit from turning the loop unbounded and silent.
	return ChunkResult[T]{Chunk: c, Output: zero, Attempts: p.Attempts}, fmt.Errorf("%w: the attempt cap was reached", ErrTransient)
}

// failureOf renders one failure from a chunk and the error that ended it.
func failureOf(c Chunk, status string, attempts int, err error) ChunkFailure {
	reason := status
	if err != nil {
		reason = strings.TrimSpace(err.Error())
	}
	return ChunkFailure{ID: c.ID, Paths: slices.Clone(c.Paths), Status: status, Attempts: attempts,
		Reason: truncateRunes(reason, maxRunReason), Err: err}
}
