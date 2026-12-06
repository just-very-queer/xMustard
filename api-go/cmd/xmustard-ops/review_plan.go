//go:build review

package main

import (
	"context"
	"flag"
	"strings"

	"xmustard/api-go/internal/review"
	"xmustard/api-go/internal/workspaceops"
)

// `review plan` (WS-N11), built only with the review build tag. It seals the change from
// the merge base of --base to --head, partitions its diff at whole-file boundaries into
// deterministic chunks under the per-chunk bounds, and runs them through the review
// retry orchestrator with an identity step: this proves the partition, the chunk ids and
// digests, and the run verdict without a reviewer or a model. A step that reviews with a
// reviewer is the caller's; this command adds no model call and no network. A change over
// the anchoring bound is reported as cannot-fit (terminal, never retried) and a git
// failure as transient. The chunks are evidence for a review and approve nothing.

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
	backoff := fs.Int("backoff-ms", 0, "the first backoff between attempts, in ms (default: the review default)")
	if fs.Parse(args) != nil || fs.NArg() > 0 || strings.TrimSpace(*base) == "" || *chunkBytes < 0 || *chunkLines < 0 || *attempts < 0 || *backoff < 0 {
		return e.usage(usage)
	}
	got, err := workspaceops.RunReviewChunks(context.Background(), *dataDir, workspaceID, *base, *head,
		workspaceops.ReviewChunkLimits{Bytes: *chunkBytes, Lines: *chunkLines},
		workspaceops.ReviewRunPolicy{Attempts: *attempts, BackoffMS: *backoff},
		func(_ context.Context, c review.Chunk) (struct{}, error) { return struct{}{}, nil })
	if err != nil {
		return e.fail(err)
	}
	return e.emit(got)
}
