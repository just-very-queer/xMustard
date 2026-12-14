package httpapi

import (
	"net/http"

	"example.com/gold/ratelimit"
)

// WithLimiter guards next with a shared bucket.
func WithLimiter(b *ratelimit.TokenBucket, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !b.Allow() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
