package store

import "errors"

// ErrOpen is returned while the breaker refuses calls.
var ErrOpen = errors.New("circuit open")

// CircuitBreaker stops calling a dependency after consecutive errors.
type CircuitBreaker struct {
	failures  int
	threshold int
}

// Call runs fn unless the breaker is open, counting consecutive errors.
func (c *CircuitBreaker) Call(fn func() error) error {
	if c.failures >= c.threshold {
		return ErrOpen
	}
	if err := fn(); err != nil {
		c.failures++
		return err
	}
	c.failures = 0
	return nil
}
