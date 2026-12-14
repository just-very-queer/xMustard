package store

import "time"

// PollUntil checks cond every interval until it holds or the timeout passes.
func PollUntil(interval, timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(interval)
	}
	return false
}
