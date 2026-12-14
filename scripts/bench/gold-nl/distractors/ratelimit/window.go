package ratelimit

import "time"

// SlidingWindow counts calls in a moving window of time.
type SlidingWindow struct {
	size  time.Duration
	max   int
	calls []time.Time
}

// Permit records a call and refuses it once the window holds max calls.
func (w *SlidingWindow) Permit(now time.Time) bool {
	kept := w.calls[:0]
	for _, t := range w.calls {
		if now.Sub(t) < w.size {
			kept = append(kept, t)
		}
	}
	w.calls = kept
	if len(w.calls) >= w.max {
		return false
	}
	w.calls = append(w.calls, now)
	return true
}
