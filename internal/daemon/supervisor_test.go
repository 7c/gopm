package daemon

import (
	"math"
	"testing"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

func TestCalculateRestartDelay_ExpBackoffNoOverflow(t *testing.T) {
	policy := protocol.RestartPolicy{
		RestartDelay: protocol.Duration{Duration: 2 * time.Second},
		MaxDelay:     protocol.Duration{Duration: 30 * time.Second},
		ExpBackoff:   true,
	}

	cases := []struct {
		restarts int
		want     time.Duration
	}{
		{0, 2 * time.Second},
		{1, 4 * time.Second},
		{2, 8 * time.Second},
		{3, 16 * time.Second},
		{4, 30 * time.Second},
		{10, 30 * time.Second},
		{31, 30 * time.Second},
		{32, 30 * time.Second},
		{33, 30 * time.Second}, // previously wrapped negative with int64 << 33
		{63, 30 * time.Second},
		{64, 30 * time.Second}, // previously shifted out completely to 0
		{1000, 30 * time.Second},
		{120000, 30 * time.Second},
		{-1, 2 * time.Second},
	}

	for _, tc := range cases {
		got := calculateRestartDelay(policy, tc.restarts)
		if got != tc.want {
			t.Errorf("calculateRestartDelay(restarts=%d) = %v, want %v", tc.restarts, got, tc.want)
		}
	}
}

func TestCalculateRestartDelay_EdgeCases(t *testing.T) {
	// Constant delay (ExpBackoff=false) ignores restarts and MaxDelay.
	constPolicy := protocol.RestartPolicy{
		RestartDelay: protocol.Duration{Duration: 5 * time.Second},
		MaxDelay:     protocol.Duration{Duration: 2 * time.Second},
		ExpBackoff:   false,
	}
	if got := calculateRestartDelay(constPolicy, 100); got != 5*time.Second {
		t.Errorf("constant delay = %v, want 5s", got)
	}

	// ExpBackoff with MaxDelay=0 caps at math.MaxInt64 instead of overflowing negative/zero.
	uncapped := protocol.RestartPolicy{
		RestartDelay: protocol.Duration{Duration: 2 * time.Second},
		MaxDelay:     protocol.Duration{Duration: 0},
		ExpBackoff:   true,
	}
	if got := calculateRestartDelay(uncapped, 32); got != (2*time.Second)<<32 {
		t.Errorf("uncapped restarts=32: got %v, want %v", got, (2*time.Second)<<32)
	}
	for _, r := range []int{33, 63, 64, 1000} {
		got := calculateRestartDelay(uncapped, r)
		if got <= 0 || got != time.Duration(math.MaxInt64) {
			t.Errorf("uncapped restarts=%d: got %v, want MaxInt64", r, got)
		}
	}

	// ExpBackoff where base >= MaxDelay clamps immediately even at restarts=0.
	clamped := protocol.RestartPolicy{
		RestartDelay: protocol.Duration{Duration: 60 * time.Second},
		MaxDelay:     protocol.Duration{Duration: 30 * time.Second},
		ExpBackoff:   true,
	}
	if got := calculateRestartDelay(clamped, 0); got != 30*time.Second {
		t.Errorf("clamped restarts=0: got %v, want 30s", got)
	}

	// Zero or negative RestartDelay returns 0.
	zeroPolicy := protocol.RestartPolicy{
		RestartDelay: protocol.Duration{Duration: 0},
		MaxDelay:     protocol.Duration{Duration: 30 * time.Second},
		ExpBackoff:   true,
	}
	if got := calculateRestartDelay(zeroPolicy, 50); got != 0 {
		t.Errorf("zero delay = %v, want 0", got)
	}
}
