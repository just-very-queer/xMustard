//go:build review

package workspaceops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"xmustard/api-go/internal/review"
)

// Review-run orchestration (WS-N11), built only with the review build tag: it seals
// the change merge approval digests (observeChange, the same bytes), partitions its
// diff into deterministic chunks (review.Partition), and drives those chunks through
// review.Run with the caller's step and retry policy. The step keeps the review
// package free of git and of workspace state: a caller that reviews with a model, a
// rule pack or a reader passes a step of its own and gets back the chunks that
// succeeded beside the failed chunk ids and reasons.
//
// This binds the contract, not a reviewer: it adds no model call, no network and no
// process beyond the hardened git calls (the gitdiff policy, bounded by a timeout)
// that merge approval and anchoring already make. Its own refusals carry the review
// package's classes: a change over the anchoring bound is ErrCannotFit, and so is a
// diff part no chunk can hold, both terminal and never retried, so the run cannot read
// as complete; a git failure while sealing the change is ErrTransient (retryable under
// the policy); invalid input and cancellation are neither.

// ReviewRunLabel is the label every chunked review carries: it binds a plan and a run
// verdict as evidence, and approves nothing.
const ReviewRunLabel = "evidence only: a chunk plan and a run verdict are deterministic facts " +
	"about the sealed change, not verdicts; no review result approves a change"

// ReviewChunkLimits are the per-chunk bounds a review run partitions its change under.
// A zero field takes review.DefaultChunkBytes or review.DefaultChunkLines.
type ReviewChunkLimits struct {
	Bytes int `json:"bytes,omitempty"`
	Lines int `json:"lines,omitempty"`
}

// ReviewRunPolicy is the retry policy a caller passes, mirroring review.Policy: a zero
// policy takes the review package's defaults (OQ-N11: one bounded retry for explicit
// transient classes, with cancellation and backoff).
type ReviewRunPolicy struct {
	Attempts   int `json:"attempts,omitempty"`
	BackoffMS  int `json:"backoff_ms,omitempty"`
	MaxBackoff int `json:"max_backoff_ms,omitempty"`
}

func (p ReviewRunPolicy) reviewPolicy() review.Policy {
	return review.Policy{Attempts: p.Attempts, Backoff: milliseconds(p.BackoffMS), MaxBackoff: milliseconds(p.MaxBackoff)}
}

// milliseconds converts a flag's millisecond count; a value past the review cap takes
// the cap, so no multiplication overflows into a negative (and thus default) duration.
func milliseconds(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	if capMS := int(review.MaxChunkBackoff / time.Millisecond); ms > capMS {
		return review.MaxChunkBackoff
	}
	return time.Duration(ms) * time.Millisecond
}

// ChunkedReview is one change partitioned and reviewed: the sealed change, its chunks,
// the outputs the step produced, and the review run's verdict and failures.
type ChunkedReview[T any] struct {
	Change ReviewedChange      `json:"change"`
	Chunks []review.Chunk      `json:"chunks"`
	Run    review.RunResult[T] `json:"run"`
	Label  string              `json:"label"`
}

// PlanReviewChunks seals the change from the merge base of baseRef to headRef and
// partitions its diff into deterministic chunks. A change over the anchoring bound, or
// one whose diff holds a part no chunk can carry, is ErrCannotFit: the review cannot
// fit, and no caller may retry it as transient. Invalid input stays invalid input, and
// a cancelled or timed-out seal keeps the context's class, so neither is retried.
func PlanReviewChunks(ctx context.Context, dataDir, workspaceID, baseRef, headRef string, limits ReviewChunkLimits) (ReviewedChange, []review.Chunk, error) {
	text := &cappedText{maxBytes: anchorDiffLimit, maxLines: anchorDiffLineLimit}
	change, err := observeChange(ctx, dataDir, workspaceID, baseRef, headRef, text)
	if text.over {
		return change, nil, fmt.Errorf("%w: the change diff is over %d bytes or %d lines, and a review run does not take the heavy slot",
			review.ErrCannotFit, anchorDiffLimit, anchorDiffLineLimit)
	}
	if err != nil {
		return change, nil, classifySealError(err)
	}
	if change.MergeBase == change.Head {
		return change, nil, fmt.Errorf("%s is already in %s; there is no change to review: %w", headRef, baseRef, ErrInvalidInput)
	}
	chunks, err := partitionReviewDiff(text.String(), review.Limits{Bytes: limits.Bytes, Lines: limits.Lines})
	if err != nil {
		return change, nil, err
	}
	if len(chunks) == 0 {
		return change, nil, fmt.Errorf("the change between %s and %s has no diff sections to review: %w", baseRef, headRef, ErrInvalidInput)
	}
	return change, chunks, nil
}

// partitionReviewDiff refuses a diff that holds a part no chunk can carry (a section
// whose path cannot be read, or text before the first section) as ErrCannotFit, so a
// chunked review never reports complete over a change part it did not place, then
// partitions the rest.
func partitionReviewDiff(text string, limits review.Limits) ([]review.Chunk, error) {
	split := review.SplitDiffReport(text)
	if len(split.Unparsed) > 0 || split.Preamble > 0 {
		return nil, fmt.Errorf("%w: %d bytes of the diff and %d section(s) no chunk could carry (%s); "+
			"a chunked review would leave part of the sealed change unreviewed",
			review.ErrCannotFit, split.Preamble, len(split.Unparsed), droppedSections(split))
	}
	return review.Partition(text, limits), nil
}

// classifySealError keeps the class a seal failure already carries, so invalid input
// and a cancelled or timed-out seal are never reported or retried as transient, and
// marks any other failure (a git failure) transient. The cancelled and timed-out class
// holds because gitdiff.Run reports the context's error when the context ended, not the
// exit status of the Git it killed; the workspaceops seal tests cover it.
func classifySealError(err error) error {
	if errors.Is(err, ErrInvalidInput) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fmt.Errorf("%w: %w", review.ErrTransient, err)
}

// droppedSections names at most maxSkippedPaths of the sections no chunk could carry.
func droppedSections(split review.DiffSplit) string {
	names := split.Unparsed
	if len(names) > maxSkippedPaths {
		names = append(slices.Clone(names[:maxSkippedPaths]), "…")
	}
	if len(names) == 0 {
		return "before the first diff --git line"
	}
	return strings.Join(names, "; ")
}

// RunReviewChunks plans the change's chunks and reviews each through step under
// policy, sequentially (no process and no worker, so no budget gate). A chunk's step
// failure is classified by the review package as transient (retried), cannot-fit
// (terminal, once) or failed (terminal); successful siblings are published beside the
// failure list, and the verdict is complete only when no chunk failed. Cancellation
// returns the partial run and the context's error.
func RunReviewChunks[T any](ctx context.Context, dataDir, workspaceID, baseRef, headRef string, limits ReviewChunkLimits,
	policy ReviewRunPolicy, step review.Step[T]) (*ChunkedReview[T], error) {
	change, chunks, err := PlanReviewChunks(ctx, dataDir, workspaceID, baseRef, headRef, limits)
	if err != nil {
		return nil, err
	}
	run, runErr := review.Run(ctx, chunks, policy.reviewPolicy(), step)
	return &ChunkedReview[T]{Change: change, Chunks: chunks, Run: run, Label: ReviewRunLabel}, runErr
}
