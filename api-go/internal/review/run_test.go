package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// diffOf renders sections as a git diff, one per file, each changing a body line.
func diffOf(files ...string) string {
	var sb strings.Builder
	for _, p := range files {
		fmt.Fprintf(&sb, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,2 +1,2 @@\n context\n-old_%s\n+new_%s\n",
			p, p, p, p, p, p)
	}
	return sb.String()
}

func TestPartitionPacksFilesDeterministically(t *testing.T) {
	text := diffOf("a.go", "b.go", "c.go")
	for _, limits := range []Limits{{}, {Bytes: 1 << 20, Lines: 1 << 20}} {
		one := Partition(text, limits)
		if len(one) != 1 || !slices.Equal(one[0].Paths, []string{"a.go", "b.go", "c.go"}) || one[0].Text != text {
			t.Fatalf("a roomy budget: %+v", one)
		}
	}
	// A budget of one section packs each file alone, in diff order, never splitting one.
	perFile := Partition(text, Limits{Bytes: 1, Lines: 1})
	if len(perFile) != 3 {
		t.Fatalf("one file per chunk: %d chunks", len(perFile))
	}
	for i, want := range []string{"a.go", "b.go", "c.go"} {
		c := perFile[i]
		if c.ID != fmt.Sprintf("chunk-%d", i+1) || c.Index != i || !slices.Equal(c.Paths, []string{want}) ||
			c.Bytes != len(c.Text) || c.Lines != 7 || len(c.Digest) != 64 {
			t.Fatalf("chunk %d = %+v", i, c)
		}
	}
	// Two sections fit a budget of two of them; the third is its own chunk.
	head := perFile[0].Bytes + perFile[1].Bytes
	pair := Partition(text, Limits{Bytes: head, Lines: 1 << 20})
	if len(pair) != 2 || !slices.Equal(pair[0].Paths, []string{"a.go", "b.go"}) || !slices.Equal(pair[1].Paths, []string{"c.go"}) ||
		pair[0].Bytes != head {
		t.Fatalf("two then one: %+v", pair)
	}
	// The same text and limits give the same ids and digests.
	again := Partition(text, Limits{Bytes: head, Lines: 1 << 20})
	if !slices.EqualFunc(pair, again, func(a, b Chunk) bool { return a.ID == b.ID && a.Digest == b.Digest && a.Bytes == b.Bytes }) {
		t.Fatalf("partition is not deterministic: %+v vs %+v", pair, again)
	}
	if got := Partition("", Limits{}); got != nil {
		t.Fatalf("an empty diff gave %+v", got)
	}
}

// A transient failure is retried once under the default policy and succeeds; the
// result names the attempts it took.
func TestRunRetriesATransientChunkOnce(t *testing.T) {
	chunks := Partition(diffOf("a.go"), Limits{Bytes: 1, Lines: 1})
	var calls, waits int
	var slept time.Duration
	policy := Policy{Sleep: func(ctx context.Context, d time.Duration) error {
		waits++
		slept = d
		return nil
	}}
	res, err := Run(context.Background(), chunks, policy, func(ctx context.Context, c Chunk) (string, error) {
		calls++
		if calls == 1 {
			return "", fmt.Errorf("model timed out: %w", ErrTransient)
		}
		return "ok", nil
	})
	if err != nil || !res.Complete() || len(res.Failed) != 0 || len(res.Chunks) != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if res.Chunks[0].Attempts != 2 || res.Chunks[0].Output != "ok" || calls != 2 || waits != 1 || slept != DefaultChunkBackoff {
		t.Fatalf("attempts %d, calls %d, waits %d, slept %v", res.Chunks[0].Attempts, calls, waits, slept)
	}
}

// A chunk that cannot fit is terminal: one attempt, no retry, and the run is failed
// though a sibling succeeded and was published.
func TestRunAttemptsANonFitChunkOnce(t *testing.T) {
	chunks := Partition(diffOf("a.go", "b.go"), Limits{Bytes: 1, Lines: 1})
	calls := 0
	res, err := Run(context.Background(), chunks, Policy{}, func(ctx context.Context, c Chunk) (string, error) {
		calls++
		if slices.Contains(c.Paths, "b.go") {
			return "", fmt.Errorf("over the input budget: %w", ErrCannotFit)
		}
		return "reviewed " + c.Paths[0], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(res.Chunks) != 1 || res.Chunks[0].Output != "reviewed a.go" || res.Chunks[0].Attempts != 1 {
		t.Fatalf("calls %d, chunks %+v", calls, res.Chunks)
	}
	if res.Complete() || res.Verdict != RunFailed || len(res.Failed) != 1 {
		t.Fatalf("verdict %q, failed %+v", res.Verdict, res.Failed)
	}
	f := res.Failed[0]
	if f.ID != chunks[1].ID || f.Status != FailureCannotFit || f.Attempts != 1 || !slices.Equal(f.Paths, []string{"b.go"}) ||
		!errors.Is(f.Err, ErrCannotFit) || !strings.Contains(f.Reason, "over the input budget") {
		t.Fatalf("failure = %+v", f)
	}
}

// The siblings publish beside the failure list; an ordinary failure is never retried.
func TestRunPublishesSiblingsBesideTheFailureList(t *testing.T) {
	chunks := Partition(diffOf("a.go", "b.go", "c.go"), Limits{Bytes: 1, Lines: 1})
	attempts := map[string]int{}
	res, err := Run(context.Background(), chunks, Policy{}, func(ctx context.Context, c Chunk) (int, error) {
		attempts[c.Paths[0]]++
		if slices.Contains(c.Paths, "b.go") {
			return 0, errors.New("reviewer refused") // not a typed class: terminal
		}
		return len(c.Paths[0]), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(res.Chunks, []string{"a.go", "c.go"}, func(r ChunkResult[int], p string) bool { return r.Chunk.Paths[0] == p }) {
		t.Fatalf("published %+v", res.Chunks)
	}
	if attempts["b.go"] != 1 || len(res.Failed) != 1 || res.Failed[0].Status != FailureFailed || res.Complete() {
		t.Fatalf("attempts %v, failed %+v, verdict %q", attempts, res.Failed, res.Verdict)
	}
}

// The attempt cap bounds a transient failure that never clears: the run stops after
// the cap and reports it transient, never looping.
func TestRunBoundsATransientFailure(t *testing.T) {
	chunks := Partition(diffOf("a.go"), Limits{Bytes: 1, Lines: 1})
	calls := 0
	res, err := Run(context.Background(), chunks, Policy{Attempts: 3, Sleep: func(context.Context, time.Duration) error { return nil }},
		func(ctx context.Context, c Chunk) (struct{}, error) {
			calls++
			return struct{}{}, ErrTransient
		})
	if err != nil || calls != 3 || len(res.Failed) != 1 || res.Failed[0].Status != FailureTransient || res.Failed[0].Attempts != 3 {
		t.Fatalf("calls %d, failed %+v, %v", calls, res.Failed, err)
	}
	// A caller cannot raise the cap into an unbounded loop.
	if got := (Policy{Attempts: 10}).withDefaults().Attempts; got != MaxChunkAttempts {
		t.Fatalf("attempts clamped to %d, want %d", got, MaxChunkAttempts)
	}
	// Nor can a caller raise a wait past the documented 2 s bound.
	if p := (Policy{Attempts: 3, Backoff: time.Hour, MaxBackoff: 2 * time.Hour}).withDefaults(); p.Backoff != MaxChunkBackoff || p.MaxBackoff != MaxChunkBackoff || p.backoffFor(1) != MaxChunkBackoff {
		t.Fatalf("an oversized backoff: %+v, first wait %v", p, p.backoffFor(1))
	}
	// The backoff doubles between retries and stops at the cap.
	p := Policy{Attempts: 4, Backoff: 100 * time.Millisecond, MaxBackoff: 300 * time.Millisecond}.withDefaults()
	for retry, want := range map[int]time.Duration{1: 100 * time.Millisecond, 2: 200 * time.Millisecond, 3: 300 * time.Millisecond, 4: 300 * time.Millisecond} {
		if got := p.backoffFor(retry); got != want {
			t.Errorf("backoff before retry %d = %v, want %v", retry, got, want)
		}
	}
}

// Cancellation before the run starts runs nothing; a cancellation during a wait
// stops at the next chunk and reports the context's error with the partial result.
func TestRunHonorsCancellation(t *testing.T) {
	chunks := Partition(diffOf("a.go", "b.go"), Limits{Bytes: 1, Lines: 1})
	calls := 0
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := Run(ctx, chunks, Policy{}, func(context.Context, Chunk) (int, error) { calls++; return 0, nil })
	if !errors.Is(err, context.Canceled) || calls != 0 || !res.Cancelled || res.Verdict != RunFailed || len(res.Failed) != 2 ||
		res.Failed[0].Status != FailureCancelled || res.Failed[1].Status != FailureCancelled {
		t.Fatalf("cancelled before the run: calls %d, result %+v, %v", calls, res, err)
	}

	// The first chunk succeeds; the second's transient failure waits, and the wait
	// sees the cancellation instead of a retry.
	ctx, cancel = context.WithCancel(context.Background())
	var canceled bool
	policy := Policy{Sleep: func(ctx context.Context, d time.Duration) error {
		cancel()
		canceled = true
		return ctx.Err()
	}}
	var seen []string
	strRes, strErr := Run(ctx, chunks, policy, func(ctx context.Context, c Chunk) (string, error) {
		seen = append(seen, c.Paths[0])
		if c.Paths[0] == "a.go" {
			return "ok", nil
		}
		return "", ErrTransient
	})
	if !canceled || !errors.Is(strErr, context.Canceled) || !strRes.Cancelled || len(strRes.Chunks) != 1 || strRes.Chunks[0].Output != "ok" ||
		len(strRes.Failed) != 1 || strRes.Failed[0].Status != FailureCancelled || !slices.Equal(seen, []string{"a.go", "b.go"}) {
		t.Fatalf("cancelled in the wait: seen %v, result %+v, %v", seen, strRes, strErr)
	}
}

func TestRunRefusesAnEmptyRun(t *testing.T) {
	if _, err := Run(context.Background(), nil, Policy{}, func(context.Context, Chunk) (int, error) { return 0, nil }); !errors.Is(err, ErrNoChunks) {
		t.Fatalf("no chunks: %v", err)
	}
	if _, err := Run[int](context.Background(), Partition(diffOf("a.go"), Limits{}), Policy{}, nil); err == nil {
		t.Fatal("no step was accepted")
	}
}
