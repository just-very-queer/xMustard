package agentloop

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"xmustard/api-go/internal/modelrelay"
)

const (
	maxRetries    = 10 // in a row, for one answer
	retryBase     = 500 * time.Millisecond
	retryCap      = 8 * time.Second // of a computed delay; an endpoint's hint may exceed it
	maxRetryDelay = 5 * time.Minute // a longer hint ends the run instead of holding it
)

// retries says for every failure class whether the same request may succeed later.
var retries = map[modelrelay.Class]bool{
	modelrelay.RateLimit:       true,
	modelrelay.Overloaded:      true,
	modelrelay.Provider:        true,
	modelrelay.Timeout:         true,
	modelrelay.Network:         true,
	modelrelay.ContextOverflow: false,
	modelrelay.PayloadTooLarge: false,
	modelrelay.InvalidRequest:  false,
	modelrelay.Auth:            false,
	modelrelay.ContentFilter:   false,
	modelrelay.Protocol:        false,
}

// retryDelay is how long to wait before retry n, counted from 0, and whether to retry f
// at all.
func retryDelay(f *modelrelay.Failure, n int, now time.Time) (time.Duration, bool) {
	if !retries[f.Class] || n >= maxRetries {
		return 0, false
	}
	d := min(retryBase<<n, retryCap)
	d = d/2 + rand.N(d/2+1)
	d = max(d, retryHint(f.RetryAfter, now))
	return d, d <= maxRetryDelay
}

// retryHint reads both forms of Retry-After: seconds and an HTTP date. 0 is no hint.
func retryHint(s string, now time.Time) time.Duration {
	if n, err := strconv.Atoi(s); err == nil {
		// bounded before the multiplication, which a huge number would overflow
		return time.Duration(max(0, min(n, int(maxRetryDelay/time.Second)+1))) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		return max(0, t.Sub(now))
	}
	return 0
}

// wait returns after d, or at once when ctx ends.
func wait(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
