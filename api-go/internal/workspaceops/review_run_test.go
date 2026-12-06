//go:build review

package workspaceops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"xmustard/api-go/internal/review"
)

// runReview is RunReviewChunks over the reviewRepo fixture (main→feature changes a.go
// and adds b.go), with the step given.
func runReview(t testing.TB, dir, ws string, limits ReviewChunkLimits, step review.Step[string]) *ChunkedReview[string] {
	t.Helper()
	got, err := RunReviewChunks(context.Background(), dir, ws, "main", "HEAD", limits, ReviewRunPolicy{}, step)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A run seals the change merge approval digests, partitions it into deterministic
// chunks, and reviews them.
func TestReviewRunPlansTheSealedChange(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	first := runReview(t, dir, ws, ReviewChunkLimits{Bytes: 1, Lines: 1}, func(_ context.Context, c review.Chunk) (string, error) {
		return strings.Join(c.Paths, ","), nil
	})
	change, err := DiffReviewedChange(context.Background(), dir, ws, "main", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if first.Change.DiffSHA256 != change.DiffSHA256 || first.Change.Head != change.Head || first.Label != ReviewEvidenceLabel || !first.Run.Complete() {
		t.Fatalf("change %+v, label %q, verdict %q", first.Change, first.Label, first.Run.Verdict)
	}
	// One chunk per changed file, in diff order; the step sees each file's own chunk.
	if len(first.Chunks) != 2 || !slices.EqualFunc(first.Run.Chunks, []string{"a.go", "b.go"},
		func(r review.ChunkResult[string], p string) bool { return r.Output == p }) {
		t.Fatalf("chunks %+v, outputs %+v", first.Chunks, first.Run.Chunks)
	}
	if first.Chunks[0].ID != "chunk-1" || first.Chunks[1].ID != "chunk-2" || len(first.Chunks[0].Digest) != 64 {
		t.Fatalf("ids %+v", first.Chunks)
	}
	// The same change plans the same chunks.
	again := runReview(t, dir, ws, ReviewChunkLimits{Bytes: 1, Lines: 1}, func(context.Context, review.Chunk) (string, error) { return "", nil })
	if !slices.EqualFunc(first.Chunks, again.Chunks, func(a, b review.Chunk) bool { return a.ID == b.ID && a.Digest == b.Digest }) {
		t.Fatal("the plan is not deterministic")
	}
}

// A transient chunk failure succeeds on the bounded retry; a non-fit chunk is
// attempted once and fails the run even though its sibling succeeded and was published.
func TestReviewRunRetriesTransientAndRefusesNonFit(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	// Answers each path: a.go is transient once, then succeeds; b.go cannot fit.
	calls := map[string]int{}
	got := runReview(t, dir, ws, ReviewChunkLimits{Bytes: 1, Lines: 1}, func(_ context.Context, c review.Chunk) (string, error) {
		p := c.Paths[0]
		calls[p]++
		switch p {
		case "a.go":
			if calls[p] == 1 {
				return "", fmt.Errorf("model hiccup: %w", review.ErrTransient)
			}
			return "reviewed " + p, nil
		default:
			return "", fmt.Errorf("input over budget: %w", review.ErrCannotFit)
		}
	})
	if calls["a.go"] != 2 || calls["b.go"] != 1 {
		t.Fatalf("calls %v", calls)
	}
	if len(got.Run.Chunks) != 1 || got.Run.Chunks[0].Output != "reviewed a.go" || got.Run.Chunks[0].Attempts != 2 {
		t.Fatalf("published %+v", got.Run.Chunks)
	}
	if got.Run.Complete() || len(got.Run.Failed) != 1 || got.Run.Failed[0].Status != review.FailureCannotFit || got.Run.Failed[0].Attempts != 1 {
		t.Fatalf("verdict %q, failed %+v", got.Run.Verdict, got.Run.Failed)
	}
}

// The whole change over the anchoring bound cannot fit: the plan refuses it as
// ErrCannotFit, never as a transient failure, and no chunk runs.
func TestReviewRunCannotFitWholeChange(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	restore := lower(&anchorDiffLimit, 16)
	defer restore()
	ran := false
	_, err := RunReviewChunks(context.Background(), dir, ws, "main", "HEAD", ReviewChunkLimits{},
		ReviewRunPolicy{}, func(context.Context, review.Chunk) (string, error) { ran = true; return "", nil })
	if !errors.Is(err, review.ErrCannotFit) || errors.Is(err, review.ErrTransient) || ran {
		t.Fatalf("a change over the bound: %v (ran %v)", err, ran)
	}
	if _, _, err := PlanReviewChunks(context.Background(), dir, ws, "main", "HEAD", ReviewChunkLimits{Bytes: 1, Lines: 1}); !errors.Is(err, review.ErrCannotFit) {
		t.Fatalf("plan: %v", err)
	}
}

// Cancellation stops the run at the next chunk and returns the partial result with
// the context's error; no later chunk runs.
func TestReviewRunHonorsCancellation(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	var seen []string
	got, err := RunReviewChunks(ctx, dir, ws, "main", "HEAD", ReviewChunkLimits{Bytes: 1, Lines: 1}, ReviewRunPolicy{},
		func(_ context.Context, c review.Chunk) (string, error) {
			seen = append(seen, c.Paths[0])
			cancel()
			return "", nil
		})
	if !errors.Is(err, context.Canceled) || !got.Run.Cancelled || !slices.Equal(seen, []string{"a.go"}) || len(got.Run.Failed) != 1 ||
		got.Run.Failed[0].Status != review.FailureCancelled {
		t.Fatalf("seen %v, verdict %q, failed %+v, %v", seen, got.Run.Verdict, got.Run.Failed, err)
	}
}

// A change with no diff sections to review (a head already in the base) is invalid
// input, not an empty complete run.
func TestReviewRunRefusesAHeadAlreadyInTheBase(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	if _, err := RunReviewChunks(context.Background(), dir, ws, "feature", "HEAD", ReviewChunkLimits{Bytes: 1, Lines: 1},
		ReviewRunPolicy{}, func(context.Context, review.Chunk) (string, error) { return "", nil }); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a head in the base: %v", err)
	}
}

// The retry policy's attempt cap clamps into the review package's bound, so a caller
// cannot turn a transient failure into an unbounded loop.
func TestReviewRunPolicyClamps(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	limits := ReviewChunkLimits{Bytes: 1, Lines: 1}
	_, chunks, err := PlanReviewChunks(context.Background(), dir, ws, "main", "HEAD", limits)
	if err != nil || len(chunks) != 2 {
		t.Fatalf("chunks %d: %v", len(chunks), err)
	}
	calls := 0
	// A step that always fails transiently ends after the review package's cap, not
	// the caller's 100 attempts.
	if _, err := RunReviewChunks(context.Background(), dir, ws, "main", "HEAD", limits, ReviewRunPolicy{Attempts: 100, BackoffMS: 1},
		func(context.Context, review.Chunk) (string, error) {
			calls++
			return "", review.ErrTransient
		}); err != nil {
		t.Fatal(err)
	}
	if want := len(chunks) * review.MaxChunkAttempts; calls != want {
		t.Fatalf("calls %d, want %d (%d chunks x %d attempts)", calls, want, len(chunks), review.MaxChunkAttempts)
	}
}
