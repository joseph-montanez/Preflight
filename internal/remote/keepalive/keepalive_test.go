package keepalive

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

var errProbe = errors.New("probe failed")

func TestTicksResetFailures(t *testing.T) {
	var calls atomic.Int32
	var dead atomic.Int32
	r := Start(5*time.Millisecond, func() error {
		// Fail twice, succeed once, then fail twice: never 3 in a row.
		if calls.Add(1)%3 == 0 {
			return nil
		}
		return errProbe
	}, func() { dead.Add(1) })
	if r == nil {
		t.Fatal("Start returned nil for valid interval")
	}
	time.Sleep(60 * time.Millisecond)
	r.Stop()
	if got := dead.Load(); got != 0 {
		t.Fatalf("onDead fired %d times, want 0 (successes reset the count)", got)
	}
}

func TestThreeConsecutiveFailuresFiresOnce(t *testing.T) {
	var dead atomic.Int32
	r := Start(5*time.Millisecond, func() error { return errProbe }, func() { dead.Add(1) })
	// Wait for the runner to give up on its own (3 ticks), then stop.
	time.Sleep(200 * time.Millisecond)
	r.Stop()
	r.Stop() // idempotent
	if got := dead.Load(); got != 1 {
		t.Fatalf("onDead fired %d times, want exactly 1", got)
	}
}

func TestDisabledReturnsNil(t *testing.T) {
	if Start(0, func() error { return nil }, nil) != nil {
		t.Fatal("zero interval must return nil")
	}
	if Start(-time.Second, func() error { return nil }, nil) != nil {
		t.Fatal("negative interval must return nil")
	}
	if Start(time.Second, nil, nil) != nil {
		t.Fatal("nil send must return nil")
	}
	var r *Runner
	r.Stop() // nil stop is a no-op
}

func TestStopIsIdempotent(t *testing.T) {
	r := Start(time.Hour, func() error { return nil }, nil)
	if r == nil {
		t.Fatal("Start returned nil")
	}
	r.Stop()
	r.Stop()
}
