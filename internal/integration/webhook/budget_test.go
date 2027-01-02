package webhook

import (
	"errors"
	"fmt"
	"sync"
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

func TestNewRetryBudget_Validation(t *testing.T) {
	cases := []struct {
		name string
		cfg  BudgetConfig
	}{
		{"zero window", BudgetConfig{Window: 0, Buckets: 10, MaxTargets: 10}},
		{"negative window", BudgetConfig{Window: -time.Second, Buckets: 10, MaxTargets: 10}},
		{"zero buckets", BudgetConfig{Window: time.Second, Buckets: 0, MaxTargets: 10}},
		{"bucket sub-nanosecond", BudgetConfig{Window: 5 * time.Nanosecond, Buckets: 10, MaxTargets: 10}},
		{"negative ratio bps", BudgetConfig{Window: time.Second, Buckets: 10, MaxRetryRatioBPS: -1, MaxTargets: 10}},
		{"negative min retries", BudgetConfig{Window: time.Second, Buckets: 10, MinRetriesPerWindow: -1, MaxTargets: 10}},
		{"zero max targets", BudgetConfig{Window: time.Second, Buckets: 10, MaxTargets: 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewRetryBudget(tc.cfg); !errors.Is(err, ErrInvalidBudgetConfig) {
				t.Fatalf("expected ErrInvalidBudgetConfig, got %v", err)
			}
		})
	}
}

func TestRetryBudget_MinFloorAndRatioCap(t *testing.T) {
	clk := newFakeClock(time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC))
	b, err := NewRetryBudget(BudgetConfig{
		Window:              10 * time.Second,
		Buckets:             10,
		MaxRetryRatioBPS:    2000, // 20%
		MinRetriesPerWindow: 3,
		MaxTargets:          16,
		Now:                 clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRetryBudget: %v", err)
	}

	target := "https://hooks.example.com/a"
	// Unknown target respects min floor (3).
	if !b.AllowRetry(target) {
		t.Fatalf("expected AllowRetry true for cold target with MinRetriesPerWindow=3")
	}
	for range 3 {
		if !b.AllowRetry(target) {
			t.Fatalf("expected retry allowed within floor")
		}
		b.RecordAttempt(target, true)
	}
	if b.AllowRetry(target) {
		t.Fatalf("expected retry blocked after reaching floor of 3")
	}

	// 25 originals at 20% = 5 retries allowed (> floor of 3).
	for range 25 {
		b.RecordAttempt(target, false)
	}
	snap := b.Snapshot(target)
	if snap.Originals != 25 || snap.Retries != 3 || snap.Limit != 5 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if !b.AllowRetry(target) {
		t.Fatalf("expected retry #4 allowed under ratio cap 5")
	}
	b.RecordAttempt(target, true)
	b.RecordAttempt(target, true)
	if b.AllowRetry(target) {
		t.Fatalf("expected retry #6 blocked at ratio cap 5")
	}
}

func TestRetryBudget_RingBufferWrapAndHugeClockJump(t *testing.T) {
	clk := newFakeClock(time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC))
	b, err := NewRetryBudget(BudgetConfig{
		Window:              4 * time.Second,
		Buckets:             4,
		MaxRetryRatioBPS:    5000, // 50%
		MinRetriesPerWindow: 1,
		MaxTargets:          8,
		Now:                 clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRetryBudget: %v", err)
	}

	target := "https://hooks.example.com/wrap"
	b.RecordAttempt(target, false)
	b.RecordAttempt(target, false)
	b.RecordAttempt(target, true) // bucket 0: 2 orig, 1 retry -> blocked
	if b.AllowRetry(target) {
		t.Fatalf("expected blocked at 1/1")
	}

	// Advance 2s (bucket 2): bucket 0 still in window.
	clk.Advance(2 * time.Second)
	if b.AllowRetry(target) {
		t.Fatalf("expected still blocked while bucket 0 is inside window")
	}
	b.RecordAttempt(target, false)
	b.RecordAttempt(target, false) // bucket 2: +2 orig -> total 4 orig -> limit 2
	if !b.AllowRetry(target) {
		t.Fatalf("expected retry allowed once total originals reach 4")
	}

	// Advance 2s more (bucket 4): wraps and evicts bucket 0 (2 orig, 1 retry).
	clk.Advance(2 * time.Second)
	snap := b.Snapshot(target)
	if snap.Originals != 2 || snap.Retries != 0 || snap.Limit != 1 {
		t.Fatalf("after wrap: got %+v, want {Originals:2 Retries:0 Limit:1}", snap)
	}

	// Huge clock jump clears everything cleanly in O(Buckets).
	clk.Advance(365 * 24 * time.Hour)
	snap = b.Snapshot(target)
	if snap.Originals != 0 || snap.Retries != 0 || snap.Limit != 1 {
		t.Fatalf("after huge jump: got %+v, want {Originals:0 Retries:0 Limit:1}", snap)
	}

	// Backward clock jump does not panic or drop counts.
	b.RecordAttempt(target, false)
	clk.Advance(-24 * time.Hour)
	if snap := b.Snapshot(target); snap.Originals != 1 {
		t.Fatalf("after backward clock jump: got Originals=%d, want 1", snap.Originals)
	}
}

func TestRetryBudget_TargetIsolationAndLRUEviction(t *testing.T) {
	clk := newFakeClock(time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC))
	b, err := NewRetryBudget(BudgetConfig{
		Window:              10 * time.Second,
		Buckets:             5,
		MaxRetryRatioBPS:    0,
		MinRetriesPerWindow: 1,
		MaxTargets:          2,
		Now:                 clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRetryBudget: %v", err)
	}

	b.RecordAttempt("target-a", true)
	b.RecordAttempt("target-b", false)
	if b.AllowRetry("target-a") || !b.AllowRetry("target-b") {
		t.Fatalf("targets should be isolated")
	}

	// Touch target-a so target-b becomes LRU.
	_ = b.Snapshot("target-a")
	b.RecordAttempt("target-c", false)

	if b.Len() != 2 {
		t.Fatalf("len = %d, want 2", b.Len())
	}
	if b.AllowRetry("target-a") {
		t.Fatalf("target-a should have been retained (MRU)")
	}
	if b.Snapshot("target-b").Originals != 0 {
		t.Fatalf("target-b should have been evicted (LRU)")
	}
}

func TestRetryBudget_BlankTargetsNilAndConcurrency(t *testing.T) {
	var nilBudget *RetryBudget
	if nilBudget.AllowRetry("a") {
		t.Fatalf("nil budget must deny retry")
	}
	nilBudget.RecordAttempt("a", false)

	clk := newFakeClock(time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC))
	b, err := NewRetryBudget(BudgetConfig{
		Window:              10 * time.Second,
		Buckets:             10,
		MaxRetryRatioBPS:    2000,
		MinRetriesPerWindow: 2,
		MaxTargets:          10,
		Now:                 clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRetryBudget: %v", err)
	}
	b.RecordAttempt("   ", false)
	if b.AllowRetry("   ") || b.Len() != 0 {
		t.Fatalf("blank target must be ignored")
	}

	// Overflow-safe ratio helper check.
	if got := mulDivBPS(100_000, 2000); got != 20_000 {
		t.Fatalf("mulDivBPS(100_000, 2000) = %d, want 20000", got)
	}

	// Concurrent stress test.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			target := fmt.Sprintf("https://hooks.example.com/%d", id%4)
			for i := range 200 {
				b.RecordAttempt(target, i%5 == 0)
				_ = b.AllowRetry(target)
				_ = b.Snapshot(target)
			}
		}(g)
	}
	wg.Wait()
}
