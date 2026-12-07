//go:build review

package workspaceops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	if first.Change.DiffSHA256 != change.DiffSHA256 || first.Change.Head != change.Head || first.Label != ReviewRunLabel || !first.Run.Complete() {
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

// A seal failure keeps the class it already carries: invalid input (a typo'd or
// option-shaped ref, an unknown workspace) and cancellation are never reported as the
// retryable class, while a git failure is.
func TestReviewRunKeepsInputAndWorldClassesApart(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	limits := ReviewChunkLimits{Bytes: 1, Lines: 1}
	for name, err := range map[string]error{
		"a typo'd ref":         PlanError(t, dir, ws, "main", "nope", limits),
		"an option-shaped ref": PlanError(t, dir, ws, "main", "--force", limits),
		"an unknown workspace": PlanError(t, dir, "wsMissing", "main", "HEAD", limits),
	} {
		if errors.Is(err, review.ErrTransient) || errors.Is(err, review.ErrCannotFit) {
			t.Errorf("%s took a retryable class: %v", name, err)
		}
	}
	if err := PlanError(t, dir, ws, "main", "nope", limits); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a typo'd ref is not invalid input: %v", err)
	}
	if err := PlanError(t, dir, "wsMissing", "main", "HEAD", limits); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an unknown workspace: %v", err)
	}
	if err := PlanError(t, dir, ws, "main", "--force", limits); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("an option-shaped ref is not invalid input: %v", err)
	}

	// A git failure while sealing (a needed object is gone) is transient.
	dir, ws, root, git := reviewRepo(t)
	blob := git("rev-parse", "HEAD:a.go")
	if err := os.Remove(filepath.Join(root, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	if err := PlanError(t, dir, ws, "main", "HEAD", limits); !errors.Is(err, review.ErrTransient) || errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a git failure while sealing: %v", err)
	}
}

// A cancelled seal and a timed-out seal each keep the context's class, never the
// retryable one: a Git killed after the deadline exits non-zero, so the seal must report
// the context's error rather than an exit status. The timeout case runs a real git
// read past a deadline lowered to force it.
func TestReviewRunAMonitoredSealKeepsTheContextsClass(t *testing.T) {
	limits := ReviewChunkLimits{Bytes: 1, Lines: 1}
	// A context already cancelled: the seal answers before any Git is started, and its
	// class is the context's.
	dir, ws, _, _ := reviewRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := PlanReviewChunks(ctx, dir, ws, "main", "HEAD", limits); !errors.Is(err, context.Canceled) ||
		errors.Is(err, review.ErrTransient) {
		t.Fatalf("a cancelled seal: %v", err)
	}

	// A deadline that has already passed makes every git read inside the seal answer
	// DeadlineExceeded, which must not be folded into invalid input or transient.
	dir, ws, _, _ = reviewRepo(t)
	dctx, dcancel := context.WithDeadline(context.Background(), time.Time{})
	defer dcancel()
	if _, _, err := PlanReviewChunks(dctx, dir, ws, "main", "HEAD", limits); !errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, review.ErrTransient) || errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a timed-out seal: %v", err)
	}

	// And a seal that runs real Git past its own timeout keeps the class too: the
	// timeout the seal passes to gitdiff is lowered below the run, so the Git a
	// repository this small would finish in a second is instead killed.
	dir, ws, _, _ = reviewRepo(t)
	restore := lower(&reviewDiffTimeout, time.Nanosecond)
	defer restore()
	if _, _, err := PlanReviewChunks(context.Background(), dir, ws, "main", "HEAD", limits); !errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, review.ErrTransient) || errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a seal past its git timeout: %v", err)
	}
}

// PlanError runs PlanReviewChunks and returns its (non-nil) error.
func PlanError(t testing.TB, dir, ws, base, head string, limits ReviewChunkLimits) error {
	t.Helper()
	_, _, err := PlanReviewChunks(context.Background(), dir, ws, base, head, limits)
	if err == nil {
		t.Fatalf("%s..%s: no error", base, head)
	}
	return err
}

// A part of the diff no chunk can carry (a section whose path cannot be read, or text
// before the first section) fails the plan as cannot-fit, so a complete verdict never
// hides an unreviewed part of the change. A clean diff partitions as before.
func TestReviewRunRefusesADiffPartNoChunkCarries(t *testing.T) {
	// SplitDiff cannot read this section: it has no ---/+++ lines (a binary change),
	// and its header's two names differ, so headerPath gives nothing back.
	dropped := "diff --git a/odd path b/other path\nindex 0000000..1234567\n" +
		"Binary files a/odd path and b/other path differ\n"
	if _, err := partitionReviewDiff(dropped, review.Limits{Bytes: 1, Lines: 1}); !errors.Is(err, review.ErrCannotFit) {
		t.Fatalf("a dropped section: %v", err)
	}
	if _, err := partitionReviewDiff("leading text\n"+dropped, review.Limits{Bytes: 1, Lines: 1}); !errors.Is(err, review.ErrCannotFit) {
		t.Fatalf("a preamble: %v", err)
	}
	clean := "diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n"
	chunks, err := partitionReviewDiff(clean, review.Limits{Bytes: 1, Lines: 1})
	if err != nil || len(chunks) != 1 || !slices.Equal(chunks[0].Paths, []string{"x.go"}) {
		t.Fatalf("a clean diff: %+v, %v", chunks, err)
	}
}
