package imapwatch

import (
	"errors"
	"math/rand/v2"
	"time"
)

// retryPolicy decides how long to wait before connecting again.
type retryPolicy struct {
	// min and max bound the wait after a lost connection or a network
	// error. The wait doubles with each failure in a row.
	min, max time.Duration

	// slowMin and slowMax do the same for a failure that reconnecting will
	// not fix, such as a rejected password. Those are retried slowly, because
	// repeated failed logins can get an account locked.
	slowMin, slowMax time.Duration

	// stableAfter is how long a folder must have been watched before earlier
	// failures are forgotten.
	stableAfter time.Duration

	// jitter spreads the waits, so that several watchers that lost their
	// connections together do not all come back in the same instant.
	jitter func(time.Duration) time.Duration
}

var defaultRetry = retryPolicy{
	min:         time.Second,
	max:         time.Minute,
	slowMin:     time.Minute,
	slowMax:     30 * time.Minute,
	stableAfter: time.Minute,
	jitter:      jitter,
}

// jitter changes d by up to a fifth either way.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// retryState counts failures in a row for one watcher.
type retryState struct {
	policy     retryPolicy
	failures   int
	persistent bool
}

// next records a failed session and returns how long to wait before the next
// one. uptime is how long the session watched the folder before it failed.
func (s *retryState) next(persistent bool, uptime time.Duration) time.Duration {
	if uptime >= s.policy.stableAfter || persistent != s.persistent {
		s.failures = 0
	}
	s.persistent = persistent

	lo, hi := s.policy.min, s.policy.max
	if persistent {
		lo, hi = s.policy.slowMin, s.policy.slowMax
	}
	delay := lo
	for i := 0; i < s.failures && delay < hi; i++ {
		delay *= 2
	}
	delay = min(delay, hi)
	s.failures++

	return s.policy.jitter(delay)
}

// persistentError marks a failure that reconnecting will not fix by itself.
type persistentError struct{ err error }

func (e *persistentError) Error() string { return e.err.Error() }
func (e *persistentError) Unwrap() error { return e.err }

func persistent(err error) error { return &persistentError{err} }

func isPersistent(err error) bool {
	var p *persistentError
	return errors.As(err, &p)
}
