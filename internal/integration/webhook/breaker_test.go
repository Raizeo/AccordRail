package webhook

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestBreakerClosedToOpenAndResetOnSuccess(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cb := NewCircuitBreaker(BreakerConfig{
		FailureThreshold: 3,
		OpenCooldown:     10 * time.Second,
		Now:              clk.Now,
	})

	target := "https://partner-a.example/webhook"
	if probe, err := cb.Allow(target); err != nil || probe {
		t.Fatalf("Allow(initial) = (%v, %v), want (false, nil)", probe, err)
	}

	// Two consecutive failures keep the circuit closed, and a success resets the count.
	cb.RecordFailure(target)
	cb.RecordFailure(target)
	if cb.State(target) != StateClosed {
		t.Fatalf("State after 2 failures = %s, want %s", cb.State(target), StateClosed)
	}
	cb.RecordSuccess(target)

	// Requires 3 fresh consecutive failures to open.
	cb.RecordFailure(target)
	cb.RecordFailure(target)
	if cb.State(target) != StateClosed {
		t.Fatalf("State after reset + 2 failures = %s, want %s", cb.State(target), StateClosed)
	}
	cb.RecordFailure(target)
	if cb.State(target) != StateOpen {
		t.Fatalf("State after 3 consecutive failures = %s, want %s", cb.State(target), StateOpen)
	}

	// Open rejects calls with ErrCircuitOpen and a safe RetryAfter hint.
	clk.Advance(3 * time.Second)
	probe, err := cb.Allow(target)
	if probe || !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("Allow(open) = (%v, %v), want (false, ErrCircuitOpen)", probe, err)
	}
	var openErr *CircuitOpenError
	if !errors.As(err, &openErr) || openErr.RetryAfter != 7*time.Second {
		t.Fatalf("CircuitOpenError = %#v, want RetryAfter=7s", openErr)
	}
}

func TestBreakerHalfOpenProbesAndTransitions(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cb := NewCircuitBreaker(BreakerConfig{
		FailureThreshold:  2,
		OpenCooldown:      10 * time.Second,
		HalfOpenMaxProbes: 2,
		SuccessThreshold:  2,
		Now:               clk.Now,
	})

	target := "https://partner-b.example/webhook"
	cb.RecordFailure(target)
	cb.RecordFailure(target)
	if cb.State(target) != StateOpen {
		t.Fatalf("State = %s, want open", cb.State(target))
	}

	// Advance past cooldown: admits up to HalfOpenMaxProbes=2 probes.
	clk.Advance(10 * time.Second)
	p1, err1 := cb.Allow(target)
	p2, err2 := cb.Allow(target)
	if !p1 || err1 != nil || !p2 || err2 != nil {
		t.Fatalf("probes = (%v,%v) (%v,%v), want (true,nil) for both", p1, err1, p2, err2)
	}
	if cb.State(target) != StateHalfOpen {
		t.Fatalf("State = %s, want half_open", cb.State(target))
	}

	// Third concurrent probe is rejected while 2 probes are in flight.
	p3, err3 := cb.Allow(target)
	if p3 || !errors.Is(err3, ErrCircuitOpen) {
		t.Fatalf("3rd probe = (%v, %v), want (false, ErrCircuitOpen)", p3, err3)
	}

	// Any probe failure immediately re-opens the circuit.
	cb.RecordFailure(target)
	if cb.State(target) != StateOpen {
		t.Fatalf("State after probe failure = %s, want open", cb.State(target))
	}

	// After another cooldown, 2 probe successes close the circuit.
	clk.Advance(10 * time.Second)
	if p, err := cb.Allow(target); !p || err != nil {
		t.Fatalf("Allow(probe 1) = (%v, %v), want (true, nil)", p, err)
	}
	cb.RecordSuccess(target)
	if cb.State(target) != StateHalfOpen {
		t.Fatalf("State after 1 probe success = %s, want half_open", cb.State(target))
	}
	if p, err := cb.Allow(target); !p || err != nil {
		t.Fatalf("Allow(probe 2) = (%v, %v), want (true, nil)", p, err)
	}
	cb.RecordSuccess(target)
	if cb.State(target) != StateClosed {
		t.Fatalf("State after SuccessThreshold=2 = %s, want closed", cb.State(target))
	}
}

func TestBreakerDestinationIsolationAndLRUEviction(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cb := NewCircuitBreaker(BreakerConfig{
		FailureThreshold: 1,
		OpenCooldown:     30 * time.Second,
		MaxTargets:       2,
		Now:              clk.Now,
	})

	targetA := "https://a.example/hook"
	targetB := "https://b.example/hook"
	targetC := "https://c.example/hook"

	// Open targetA; targetB remains unaffected and closed.
	cb.RecordFailure(targetA)
	if _, err := cb.Allow(targetA); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("Allow(targetA) error = %v, want ErrCircuitOpen", err)
	}
	if probe, err := cb.Allow(targetB); err != nil || probe {
		t.Fatalf("Allow(targetB) = (%v, %v), want (false, nil)", probe, err)
	}
	if cb.State(targetB) != StateClosed {
		t.Fatalf("targetB State = %s, want closed", cb.State(targetB))
	}

	// Touch targetA via RecordFailure or Allow? Allow(targetB) moved targetB to front,
	// so targetA is LRU. Adding targetC evicts targetA deterministically.
	if _, err := cb.Allow(targetB); err != nil {
		t.Fatalf("Allow(targetB) error = %v", err)
	}
	if _, err := cb.Allow(targetC); err != nil {
		t.Fatalf("Allow(targetC) error = %v", err)
	}
	if cb.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", cb.Len())
	}
	if cb.State(targetA) != StateClosed {
		t.Fatalf("evicted targetA should report default StateClosed, got %s", cb.State(targetA))
	}
}

func TestBreakerConcurrentRace(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cb := NewCircuitBreaker(BreakerConfig{
		FailureThreshold:  3,
		OpenCooldown:      50 * time.Millisecond,
		HalfOpenMaxProbes: 2,
		SuccessThreshold:  2,
		MaxTargets:        8,
		Now:               clk.Now,
	})

	var allowed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				target := fmt.Sprintf("https://target-%d.example/hook", (id+i)%12)
				probe, err := cb.Allow(target)
				if err == nil {
					allowed.Add(1)
					if i%4 == 0 {
						cb.RecordFailure(target)
					} else {
						cb.RecordSuccess(target)
					}
				} else if !errors.Is(err, ErrCircuitOpen) {
					t.Errorf("unexpected error: %v", err)
				}
				if probe && i%10 == 0 {
					clk.Advance(10 * time.Millisecond)
				}
			}
		}(g)
	}
	wg.Wait()

	if allowed.Load() == 0 {
		t.Fatal("expected some calls to be allowed")
	}
	if cb.Len() > 8 {
		t.Fatalf("Len() = %d, exceeded MaxTargets=8", cb.Len())
	}
}
