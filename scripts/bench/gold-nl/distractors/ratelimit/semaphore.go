package ratelimit

// Semaphore bounds how many workers run at once.
type Semaphore struct {
	slots chan struct{}
}

// Acquire blocks until a slot is free and takes it.
func (s *Semaphore) Acquire() {
	s.slots <- struct{}{}
}

// Release frees a slot for the next waiting worker.
func (s *Semaphore) Release() {
	<-s.slots
}
