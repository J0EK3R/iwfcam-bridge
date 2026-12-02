package protocol

import (
	"testing"
	"time"
)

func TestBackoffSequenceAndReset(t *testing.T) {
	b := NewBackoff()
	b.Rand = func() float64 { return 0.5 } // factor exactly 1: no jitter
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i, w := range want {
		if got := b.Next(0); got != w*time.Second {
			t.Errorf("step %d: %v, want %v", i, got, w*time.Second)
		}
	}
	// A short live period does not reset, a long one does.
	if got := b.Next(5 * time.Second); got != 30*time.Second {
		t.Errorf("short session reset the backoff: %v", got)
	}
	if got := b.Next(31 * time.Second); got != time.Second {
		t.Errorf("stable session did not reset: %v", got)
	}
}

func TestBackoffJitterBounds(t *testing.T) {
	b := NewBackoff()
	b.Rand = func() float64 { return 0 }
	if got := b.Next(0); got != 800*time.Millisecond {
		t.Errorf("lower bound = %v", got)
	}
	b = NewBackoff()
	b.Rand = func() float64 { return 0.999999 }
	if got := b.Next(0); got < 1190*time.Millisecond || got > 1200*time.Millisecond {
		t.Errorf("upper bound = %v", got)
	}
}
