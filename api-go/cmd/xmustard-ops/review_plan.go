//go:build review

package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"xmustard/api-go/internal/review"
	"xmustard/api-go/internal/workspaceops"
)

// `review plan` (WS-N11), built only with the review build tag. It seals the change from
// the merge base of --base to --head, partitions its diff at whole-file boundaries into
// deterministic chunks under the per-chunk bounds, and runs them through the review
// retry orchestrator with a step that checks each chunk against the bounds the caller
// asked for. A chunk over those bounds (a single diff section too big to pack) is
// reported cannot-fit: terminal, attempted once, and the run's verdict is failed. This
// proves the partition, the chunk ids and digests, and the run verdict without a reviewer
// or a model. A step that reviews with a reviewer is the caller's; this command adds no
// model call and no network, only the hardened git reads the seal makes. A change over
// the anchoring bound is also reported as cannot-fit, and a git failure as transient.
// The chunks are evidence for a review and approve nothing.

func init() { reviewCommands["plan"] = runReviewPlan }

func runReviewPlan(e opsEnv, workspaceID string, args []string) int {
	usage := "usage: xmustard-ops review plan <workspace_id> --base REF [--head REF] [--chunk-bytes N] [--chunk-lines N] " +
		"[--attempts N] [--backoff-ms N] [--data-dir DIR]"
	fs := flag.NewFlagSet("xmustard-ops review plan", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	dataDir := fs.String("data-dir", envOr(e.getenv, "XMUSTARD_DATA_DIR", "../backend/data"), "xMustard data directory")
	base := fs.String("base", "", "the ref the change merges into (required)")
	head := fs.String("head", "HEAD", "the head of the reviewed change")
	chunkBytes := fs.Int("chunk-bytes", 0, "the diff bytes one chunk may hold (default: the review default)")
	chunkLines := fs.Int("chunk-lines", 0, "the lines one chunk may hold (default: the review default)")
	attempts := fs.Int("attempts", 0, "attempts per chunk, one bounded retry by default (capped)")
	backoff := fs.Int("backoff-ms", 0, "the first backoff between attempts, in ms (default: the review default, clamped)")
	if fs.Parse(args) != nil || fs.NArg() > 0 || strings.TrimSpace(*base) == "" || *chunkBytes < 0 || *chunkLines < 0 || *attempts < 0 || *backoff < 0 {
		return e.usage(usage)
	}
	limits := workspaceops.ReviewChunkLimits{Bytes: *chunkBytes, Lines: *chunkLines}
	got, err := workspaceops.RunReviewChunks(context.Background(), *dataDir, workspaceID, *base, *head, limits,
		workspaceops.ReviewRunPolicy{Attempts: *attempts, BackoffMS: *backoff},
		func(_ context.Context, c review.Chunk) (struct{}, error) {
			if err := chunkFits(c, limits); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, nil
		})
	if err != nil {
		return e.fail(err)
	}
	if code := e.emit(got); code != 0 {
		return code
	}
	if !got.Run.Complete() {
		return exitError // the plan was printed; a chunk that could not fit fails the run
	}
	return 0
}

// chunkFits refuses a chunk over the per-chunk bounds the caller asked for. Partition
// packs sections whole, so a single section over a limit becomes a chunk of its own: it
// cannot fit the review budget, and the run reports it cannot-fit rather than complete.
func chunkFits(c review.Chunk, limits workspaceops.ReviewChunkLimits) error {
	bytes, lines := limits.Bytes, limits.Lines
	if bytes <= 0 {
		bytes = review.DefaultChunkBytes
	}
	if lines <= 0 {
		lines = review.DefaultChunkLines
	}
	if c.Bytes > bytes || c.Lines > lines {
		return fmt.Errorf("%w: chunk %s is %d bytes and %d lines, over the %d-byte and %d-line bounds",
			review.ErrCannotFit, c.ID, c.Bytes, c.Lines, bytes, lines)
	}
	return nil
}
