package application

import (
	"math/rand/v2"
	"time"
)

// Backoff is an exponential retry delay with a ceiling and jitter.
type Backoff struct {
	Base time.Duration
	Max  time.Duration
	// Jitter returns a number in [0,1); nil uses math/rand. Tests fix it.
	Jitter func() float64
}

// Delay is the wait after the attempt-th failed try (1-based): the ceiling is
// min(Max, Base*2^(attempt-1)) and the result lies in [ceiling/2, ceiling), so
// retries of different messages do not line up while the delay still grows.
func (b Backoff) Delay(attempt int) time.Duration {
	d := b.Base
	for i := 1; i < attempt && d < b.Max; i++ {
		d *= 2 // stops at Max, so it cannot overflow
	}
	d = min(d, b.Max)
	jitter := rand.Float64
	if b.Jitter != nil {
		jitter = b.Jitter
	}
	return d/2 + time.Duration(jitter()*float64(d/2))
}
