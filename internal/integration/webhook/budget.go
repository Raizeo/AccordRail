package webhook

import (
	"container/list"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

const bpsDenominator int64 = 10_000

// ErrInvalidBudgetConfig is returned when BudgetConfig violates bounds.
var ErrInvalidBudgetConfig = errors.New("webhook: invalid retry budget config")

// BudgetConfig configures a per-destination sliding-window RetryBudget.
// All ratio math uses integer basis points (2000 = 20%); zero floats are used.
type BudgetConfig struct {
	// Window is the total sliding-window duration. Must be > 0.
	Window time.Duration
	// Buckets is the number of ring-buffer buckets covering Window. Must be > 0.
	Buckets int
	// MaxRetryRatioBPS sets allowed retries as basis points of original attempts
	// in the window (for example, 2000 = 20%). Must be >= 0.
	MaxRetryRatioBPS int64
	// MinRetriesPerWindow guarantees a minimum retry allowance for low-volume
	// destinations regardless of recent original volume. Must be >= 0.
	MinRetriesPerWindow int64
	// MaxTargets bounds the number of tracked destinations using LRU eviction.
	// Must be > 0.
	MaxTargets int
	// Now overrides the clock for deterministic tests. Defaults to time.Now.
	Now func() time.Time
}

type windowBucket struct {
	originals int64
	retries   int64
}

type targetState struct {
	key             string
	buckets         []windowBucket
	head            int
	lastTick        int64
	windowOriginals int64
	windowRetries   int64
}

// BudgetSnapshot reports the current window counts for a destination.
type BudgetSnapshot struct {
	Originals int64
	Retries   int64
	Limit     int64
}

// RetryBudget tracks original and retry attempts per destination inside a
// fixed ring-buffer sliding window with bounded LRU target eviction.
// All methods are safe for concurrent use.
type RetryBudget struct {
	mu        sync.Mutex
	cfg       BudgetConfig
	bucketDur time.Duration
	epoch     time.Time
	now       func() time.Time
	targets   map[string]*list.Element
	lru       *list.List
}

// NewRetryBudget validates cfg and returns a ready RetryBudget.
func NewRetryBudget(cfg BudgetConfig) (*RetryBudget, error) {
	if cfg.Window <= 0 {
		return nil, fmt.Errorf("%w: window must be positive", ErrInvalidBudgetConfig)
	}
	if cfg.Buckets <= 0 {
		return nil, fmt.Errorf("%w: buckets must be positive", ErrInvalidBudgetConfig)
	}
	bucketDur := cfg.Window / time.Duration(cfg.Buckets)
	if bucketDur <= 0 {
		return nil, fmt.Errorf("%w: window/buckets must be at least 1ns", ErrInvalidBudgetConfig)
	}
	if cfg.MaxRetryRatioBPS < 0 {
		return nil, fmt.Errorf("%w: max_retry_ratio_bps must be non-negative", ErrInvalidBudgetConfig)
	}
	if cfg.MinRetriesPerWindow < 0 {
		return nil, fmt.Errorf("%w: min_retries_per_window must be non-negative", ErrInvalidBudgetConfig)
	}
	if cfg.MaxTargets <= 0 {
		return nil, fmt.Errorf("%w: max_targets must be positive", ErrInvalidBudgetConfig)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &RetryBudget{
		cfg:       cfg,
		bucketDur: bucketDur,
		epoch:     nowFn(),
		now:       nowFn,
		targets:   make(map[string]*list.Element),
		lru:       list.New(),
	}, nil
}

// RecordAttempt records either an original attempt (isRetry=false) or a retry
// attempt (isRetry=true) for target inside the current sliding-window bucket.
func (b *RetryBudget) RecordAttempt(target string, isRetry bool) {
	if b == nil {
		return
	}
	key := strings.TrimSpace(target)
	if key == "" {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	tick := b.currentTick()
	ts := b.getOrCreateLocked(key, tick)
	b.advanceLocked(ts, tick)

	if isRetry {
		ts.buckets[ts.head].retries++
		ts.windowRetries++
		return
	}
	ts.buckets[ts.head].originals++
	ts.windowOriginals++
}

// AllowRetry reports whether another retry attempt is currently permitted for
// target under:
//
//	windowRetries < max(MinRetriesPerWindow, (windowOriginals * MaxRetryRatioBPS) / 10000)
func (b *RetryBudget) AllowRetry(target string) bool {
	if b == nil {
		return false
	}
	key := strings.TrimSpace(target)
	if key == "" {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	tick := b.currentTick()
	elem, ok := b.targets[key]
	if !ok {
		return 0 < b.cfg.MinRetriesPerWindow
	}
	b.lru.MoveToFront(elem)
	ts := elem.Value.(*targetState)
	b.advanceLocked(ts, tick)

	return ts.windowRetries < b.limitLocked(ts.windowOriginals)
}

// Snapshot returns the current sliding-window counts and retry limit for target.
func (b *RetryBudget) Snapshot(target string) BudgetSnapshot {
	if b == nil {
		return BudgetSnapshot{}
	}
	key := strings.TrimSpace(target)
	if key == "" {
		return BudgetSnapshot{}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	tick := b.currentTick()
	elem, ok := b.targets[key]
	if !ok {
		return BudgetSnapshot{Limit: b.cfg.MinRetriesPerWindow}
	}
	b.lru.MoveToFront(elem)
	ts := elem.Value.(*targetState)
	b.advanceLocked(ts, tick)

	return BudgetSnapshot{
		Originals: ts.windowOriginals,
		Retries:   ts.windowRetries,
		Limit:     b.limitLocked(ts.windowOriginals),
	}
}

// Len returns the number of destinations currently tracked in the LRU cache.
func (b *RetryBudget) Len() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.targets)
}

func (b *RetryBudget) currentTick() int64 {
	elapsed := b.now().Sub(b.epoch)
	if elapsed <= 0 {
		return 0
	}
	return int64(elapsed / b.bucketDur)
}

func (b *RetryBudget) getOrCreateLocked(key string, tick int64) *targetState {
	if elem, ok := b.targets[key]; ok {
		b.lru.MoveToFront(elem)
		return elem.Value.(*targetState)
	}
	if len(b.targets) >= b.cfg.MaxTargets {
		if oldest := b.lru.Back(); oldest != nil {
			b.lru.Remove(oldest)
			delete(b.targets, oldest.Value.(*targetState).key)
		}
	}
	ts := &targetState{
		key:      key,
		buckets:  make([]windowBucket, b.cfg.Buckets),
		head:     0,
		lastTick: tick,
	}
	elem := b.lru.PushFront(ts)
	b.targets[key] = elem
	return ts
}

func (b *RetryBudget) advanceLocked(ts *targetState, tick int64) {
	if tick <= ts.lastTick {
		return
	}
	steps := tick - ts.lastTick
	if steps >= int64(len(ts.buckets)) {
		clear(ts.buckets)
		ts.head = 0
		ts.windowOriginals = 0
		ts.windowRetries = 0
		ts.lastTick = tick
		return
	}
	for range steps {
		ts.head = (ts.head + 1) % len(ts.buckets)
		ts.windowOriginals -= ts.buckets[ts.head].originals
		ts.windowRetries -= ts.buckets[ts.head].retries
		ts.buckets[ts.head] = windowBucket{}
	}
	ts.lastTick = tick
}

func (b *RetryBudget) limitLocked(originals int64) int64 {
	ratioLimit := mulDivBPS(originals, b.cfg.MaxRetryRatioBPS)
	if ratioLimit > b.cfg.MinRetriesPerWindow {
		return ratioLimit
	}
	return b.cfg.MinRetriesPerWindow
}

// mulDivBPS computes floor((originals * bps) / 10000) without overflowing int64.
func mulDivBPS(originals, bps int64) int64 {
	if originals <= 0 || bps <= 0 {
		return 0
	}
	q := originals / bpsDenominator
	r := originals % bpsDenominator
	if q > math.MaxInt64/bps {
		return math.MaxInt64
	}
	base := q * bps
	remPart := (r * bps) / bpsDenominator
	if remPart > math.MaxInt64-base {
		return math.MaxInt64
	}
	return base + remPart
}
