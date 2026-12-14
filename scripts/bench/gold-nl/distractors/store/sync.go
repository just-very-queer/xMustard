package store

import "time"

// SyncJob copies pending rows to the replica.
type SyncJob struct {
	push func() error
}

// Run pushes the pending rows once.
func (j *SyncJob) Run() error {
	return RetryWithBackoff(5, 100*time.Millisecond, j.push)
}
