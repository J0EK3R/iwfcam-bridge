// This file contains the reconnect delay policy: exponential backoff with
// jitter that starts over after a session that stayed up long enough.
package protocol

import (
	"math/rand/v2"
	"time"
)

// Backoff computes the pause before the next connection attempt. The zero
// value is not usable; create it with NewBackoff.
type Backoff struct {
	Min, Max    time.Duration // first delay and cap (1 s and 30 s)
	Jitter      float64       // +/- fraction applied to each delay (0.2)
	StableAfter time.Duration // a session this long resets the backoff (30 s)
	Rand        func() float64
	next        time.Duration
}

// NewBackoff returns the default policy: 1 s, 2 s, 4 s ... capped at 30 s,
// +/- 20 % jitter, reset after a session that was live for 30 s.
func NewBackoff() *Backoff {
	return &Backoff{
		Min: time.Second, Max: 30 * time.Second, Jitter: 0.2,
		StableAfter: 30 * time.Second, Rand: rand.Float64,
	}
}

// Next returns the delay before the next attempt. liveFor is how long the
// previous session streamed; zero when it failed before going live.
func (b *Backoff) Next(liveFor time.Duration) time.Duration {
	if b.next == 0 || liveFor >= b.StableAfter {
		b.next = b.Min
	}
	d := b.next
	b.next = min(b.next*2, b.Max)
	// Rand() in [0,1) maps to a factor in [1-Jitter, 1+Jitter).
	factor := 1 + b.Jitter*(2*b.Rand()-1)
	return time.Duration(float64(d) * factor)
}
