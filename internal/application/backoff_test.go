package application_test

import (
	"testing"
	"time"

	"payment-processing-platform/internal/application"
)

func TestBackoffDelay(t *testing.T) {
	const base, ceiling = time.Second, 10 * time.Second
	tests := []struct {
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{1, 0, 500 * time.Millisecond}, // lower bound: half of base
		{1, 0.5, 750 * time.Millisecond},
		{2, 0, time.Second},
		{3, 0, 2 * time.Second},
		{4, 0, 4 * time.Second},
		{5, 0, 5 * time.Second}, // 16s capped at 10s, then halved
		{5, 0.999, 9995 * time.Millisecond},
		{500, 0, 5 * time.Second}, // huge attempt: no overflow
		{0, 0, 500 * time.Millisecond},
	}
	for _, tc := range tests {
		b := application.Backoff{Base: base, Max: ceiling, Jitter: func() float64 { return tc.jitter }}
		if got := b.Delay(tc.attempt); got != tc.want {
			t.Errorf("attempt %d jitter %v: got %v, want %v", tc.attempt, tc.jitter, got, tc.want)
		}
	}
}

func TestBackoffDefaultJitterStaysInRange(t *testing.T) {
	b := application.Backoff{Base: time.Second, Max: time.Minute}
	for i := 0; i < 1000; i++ {
		if d := b.Delay(3); d < 2*time.Second || d >= 4*time.Second {
			t.Fatalf("delay %v outside [2s,4s)", d)
		}
	}
}
