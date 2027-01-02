package webhook

import (
	"container/list"
	"errors"
	"fmt"
	"sync"
	"time"
)

// BreakerState represents the lifecycle state of a destination circuit breaker.
type BreakerState string

const (
	StateClosed   BreakerState = "closed"
	StateOpen     BreakerState = "open"
	StateHalfOpen BreakerState = "half_open"

	defaultFailureThreshold  = 5
	defaultOpenCooldown      = 30 * time.Second
	defaultHalfOpenMaxProbes = 1
	defaultSuccessThreshold  = 1
	defaultMaxTargets        = 4096
)

// ErrCircuitOpen indicates the destination circuit breaker is open or has
// exhausted its half-open probe capacity.
var ErrCircuitOpen = errors.New("webhook circuit breaker open")

// CircuitOpenError wraps ErrCircuitOpen with a safe retry-after duration hint.
type CircuitOpenError struct {
	RetryAfter time.Duration
}

// Error returns a safe error message without exposing destination URLs or credentials.
func (e *CircuitOpenError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("%s (retry after %s)", ErrCircuitOpen, e.RetryAfter.Round(time.Millisecond))
	}
	return ErrCircuitOpen.Error()
}

// Unwrap returns ErrCircuitOpen for errors.Is matching.
func (e *CircuitOpenError) Unwrap() error {
	return ErrCircuitOpen
}

// BreakerConfig configures a per-destination CircuitBreaker.
type BreakerConfig struct {
	// FailureThreshold is the number of consecutive failures in closed state
	// before opening the circuit. Defaults to 5 when <= 0.
	FailureThreshold int
	// OpenCooldown is how long an open circuit rejects calls before allowing
	// half-open probes. Defaults to 30s when <= 0.
	OpenCooldown time.Duration
	// HalfOpenMaxProbes is the maximum number of simultaneous probe calls
	// admitted in half_open state. Defaults to 1 when <= 0.
	HalfOpenMaxProbes int
	// SuccessThreshold is the number of probe successes in half_open state
	// required to close the circuit. Defaults to 1 when <= 0.
	SuccessThreshold int
	// MaxTargets bounds tracked destinations via LRU eviction.
	// Defaults to 4096 when <= 0.
	MaxTargets int
	// Now provides the current time; defaults to time.Now.
	Now func() time.Time
}

type breakerEntry struct {
	target              string
	state               BreakerState
	consecutiveFailures int
	openedAt            time.Time
	halfOpenInFlight    int
	halfOpenSuccesses   int
}

// CircuitBreaker is a concurrency-safe, bounded-memory per-destination circuit
// breaker state machine.
type CircuitBreaker struct {
	mu      sync.Mutex
	cfg     BreakerConfig
	now     func() time.Time
	entries map[string]*list.Element
	lru     *list.List
}

// NewCircuitBreaker constructs a CircuitBreaker with safe defaults.
func NewCircuitBreaker(cfg BreakerConfig) *CircuitBreaker {
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = defaultFailureThreshold
	}
	if cfg.OpenCooldown <= 0 {
		cfg.OpenCooldown = defaultOpenCooldown
	}
	if cfg.HalfOpenMaxProbes <= 0 {
		cfg.HalfOpenMaxProbes = defaultHalfOpenMaxProbes
	}
	if cfg.SuccessThreshold <= 0 {
		cfg.SuccessThreshold = defaultSuccessThreshold
	}
	if cfg.MaxTargets <= 0 {
		cfg.MaxTargets = defaultMaxTargets
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &CircuitBreaker{
		cfg:     cfg,
		now:     now,
		entries: make(map[string]*list.Element, min(cfg.MaxTargets, 256)),
		lru:     list.New(),
	}
}

// Len returns the number of currently tracked destinations.
func (b *CircuitBreaker) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}

// State returns the current BreakerState for target without altering LRU order.
func (b *CircuitBreaker) State(target string) BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	elem, ok := b.entries[target]
	if !ok {
		return StateClosed
	}
	return elem.Value.(*breakerEntry).state
}

// Allow checks whether a request to target may proceed.
// When transitioning from open to half_open or admitting a half-open probe,
// Allow returns (true, nil). When rejected, it returns (false, *CircuitOpenError)
// wrapping ErrCircuitOpen.
func (b *CircuitBreaker) Allow(target string) (bool, error) {
	now := b.now()

	b.mu.Lock()
	defer b.mu.Unlock()

	e := b.getOrCreateLocked(target)
	switch e.state {
	case StateClosed:
		return false, nil
	case StateOpen:
		elapsed := now.Sub(e.openedAt)
		if elapsed < b.cfg.OpenCooldown {
			return false, &CircuitOpenError{RetryAfter: b.cfg.OpenCooldown - elapsed}
		}
		e.state = StateHalfOpen
		e.halfOpenInFlight = 1
		e.halfOpenSuccesses = 0
		e.consecutiveFailures = 0
		return true, nil
	case StateHalfOpen:
		if e.halfOpenInFlight >= b.cfg.HalfOpenMaxProbes {
			return false, &CircuitOpenError{RetryAfter: b.cfg.OpenCooldown}
		}
		e.halfOpenInFlight++
		return true, nil
	default:
		return false, nil
	}
}

// RecordSuccess records a successful delivery to target.
func (b *CircuitBreaker) RecordSuccess(target string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	elem, ok := b.entries[target]
	if !ok {
		return
	}
	b.lru.MoveToFront(elem)
	e := elem.Value.(*breakerEntry)

	switch e.state {
	case StateClosed:
		e.consecutiveFailures = 0
	case StateHalfOpen:
		if e.halfOpenInFlight > 0 {
			e.halfOpenInFlight--
		}
		e.halfOpenSuccesses++
		if e.halfOpenSuccesses >= b.cfg.SuccessThreshold {
			e.state = StateClosed
			e.consecutiveFailures = 0
			e.halfOpenInFlight = 0
			e.halfOpenSuccesses = 0
		}
	case StateOpen:
		// Keep circuit open until cooldown expires and probes succeed.
	}
}

// RecordFailure records a failed delivery to target.
func (b *CircuitBreaker) RecordFailure(target string) {
	now := b.now()

	b.mu.Lock()
	defer b.mu.Unlock()

	e := b.getOrCreateLocked(target)
	switch e.state {
	case StateClosed:
		e.consecutiveFailures++
		if e.consecutiveFailures >= b.cfg.FailureThreshold {
			e.openLocked(now)
		}
	case StateHalfOpen:
		e.openLocked(now)
	case StateOpen:
		// Preserve initial openedAt for deterministic cooldown.
	}
}

func (b *CircuitBreaker) getOrCreateLocked(target string) *breakerEntry {
	if elem, ok := b.entries[target]; ok {
		b.lru.MoveToFront(elem)
		return elem.Value.(*breakerEntry)
	}
	if len(b.entries) >= b.cfg.MaxTargets {
		if oldest := b.lru.Back(); oldest != nil {
			b.lru.Remove(oldest)
			delete(b.entries, oldest.Value.(*breakerEntry).target)
		}
	}
	entry := &breakerEntry{
		target: target,
		state:  StateClosed,
	}
	elem := b.lru.PushFront(entry)
	b.entries[target] = elem
	return entry
}

func (e *breakerEntry) openLocked(now time.Time) {
	e.state = StateOpen
	e.openedAt = now
	e.consecutiveFailures = 0
	e.halfOpenInFlight = 0
	e.halfOpenSuccesses = 0
}
