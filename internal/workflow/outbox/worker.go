package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/Raizeo/AccordRail/internal/workflow/outbox"

// Handler processes a single claimed outbox event.
// Implementations must be idempotent because delivery is at-least-once.
type Handler interface {
	Handle(ctx context.Context, event Event) error
}

// HandlerFunc adapts a function to the Handler interface.
type HandlerFunc func(ctx context.Context, event Event) error

// Handle invokes the underlying function.
func (f HandlerFunc) Handle(ctx context.Context, event Event) error {
	return f(ctx, event)
}

// Registry maps explicit event_type values to handlers.
// All methods are safe for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
}

// NewRegistry returns an empty explicit handler registry.
func NewRegistry() *Registry {
	return &Registry{handlers: make(map[string]Handler)}
}

// Register binds an event_type to a handler. Panics are avoided by returning an error
// for empty names, nil handlers, or duplicate registrations.
func (r *Registry) Register(eventType string, handler Handler) error {
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return errors.New("event type is required")
	}
	if handler == nil {
		return errors.New("handler is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.handlers[eventType]; exists {
		return fmt.Errorf("handler already registered for event type %q", eventType)
	}
	r.handlers[eventType] = handler
	return nil
}

// Lookup returns the registered handler for eventType.
func (r *Registry) Lookup(eventType string) (Handler, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[eventType]
	return h, ok
}

// Len returns the number of explicitly registered handlers.
func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.handlers)
}

// MetricsRecorder records bounded-cardinality operational metrics for the outbox worker.
// Implementations must be safe for concurrent use.
type MetricsRecorder interface {
	AddOutboxClaimed(n int)
	IncOutboxClaimErrors()
	IncOutboxInFlight()
	DecOutboxInFlight()
	RecordOutboxOutcome(outcome string, duration time.Duration)
}

const (
	metricOutcomeSucceeded  = "succeeded"
	metricOutcomeFailed     = "failed"
	metricOutcomeDeadLetter = "dead_letter"
	metricOutcomeLeaseLost  = "lease_lost"
	metricOutcomeStoreError = "store_error"
)

type noopMetrics struct{}

func (noopMetrics) AddOutboxClaimed(int)                      {}
func (noopMetrics) IncOutboxClaimErrors()                     {}
func (noopMetrics) IncOutboxInFlight()                        {}
func (noopMetrics) DecOutboxInFlight()                        {}
func (noopMetrics) RecordOutboxOutcome(string, time.Duration) {}

// Config configures the outbox worker claim loop.
type Config struct {
	WorkerID            string
	BatchSize           int
	MaxConcurrency      int
	PollInterval        time.Duration
	LeaseDuration       time.Duration
	HandlerTimeout      time.Duration
	ShutdownGrace       time.Duration
	Retry               RetryPolicy
	Metrics             MetricsRecorder
	NotifyEnabled       bool
	NotifyChannel       string
	NotifyReconnectBase time.Duration
	NotifyReconnectMax  time.Duration
	TracerProvider      trace.TracerProvider
}

// DefaultConfig returns safe default worker timings.
func DefaultConfig() Config {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "worker"
	}
	return Config{
		WorkerID:            fmt.Sprintf("%s-%d", host, os.Getpid()),
		BatchSize:           16,
		MaxConcurrency:      16,
		PollInterval:        1 * time.Second,
		LeaseDuration:       30 * time.Second,
		HandlerTimeout:      20 * time.Second,
		ShutdownGrace:       15 * time.Second,
		Retry:               DefaultRetryPolicy(),
		NotifyEnabled:       false,
		NotifyChannel:       DefaultNotifyChannel,
		NotifyReconnectBase: defaultNotifyReconnectBase,
		NotifyReconnectMax:  defaultNotifyReconnectMax,
	}
}

type eventStore interface {
	ClaimBatch(ctx context.Context, workerID string, leaseDuration time.Duration, batchSize int) ([]Event, error)
	Ack(ctx context.Context, event Event) error
	Fail(ctx context.Context, event Event, cause error, nextAttemptAt time.Time) (Status, error)
}

// Worker claims, dispatches, and acknowledges outbox events.
type Worker struct {
	store          eventStore
	registry       *Registry
	logger         *slog.Logger
	metrics        MetricsRecorder
	cfg            Config
	notifyConnect  notifyConnector
	tracerProvider trace.TracerProvider
}

// NewWorker validates configuration and constructs a Worker.
func NewWorker(store *Store, registry *Registry, logger *slog.Logger, cfg Config) (*Worker, error) {
	if store == nil {
		return nil, errors.New("outbox store is required")
	}
	var connect notifyConnector
	if cfg.NotifyEnabled {
		if store.pool == nil {
			return nil, errors.New("outbox store pool is required when notify is enabled")
		}
		connect = newPoolNotifyConnector(store.pool)
	}
	return newWorkerWithNotify(store, registry, logger, cfg, connect)
}

func newWorker(store eventStore, registry *Registry, logger *slog.Logger, cfg Config) (*Worker, error) {
	return newWorkerWithNotify(store, registry, logger, cfg, nil)
}

func newWorkerWithNotify(store eventStore, registry *Registry, logger *slog.Logger, cfg Config, connect notifyConnector) (*Worker, error) {
	if store == nil {
		return nil, errors.New("outbox store is required")
	}
	if registry == nil {
		registry = NewRegistry()
	}
	if logger == nil {
		logger = slog.Default()
	}
	metricsRecorder := cfg.Metrics
	if metricsRecorder == nil {
		metricsRecorder = noopMetrics{}
	}
	if strings.TrimSpace(cfg.WorkerID) == "" {
		return nil, errors.New("worker ID is required")
	}
	if cfg.BatchSize <= 0 {
		return nil, errors.New("batch size must be positive")
	}
	if cfg.MaxConcurrency == 0 {
		cfg.MaxConcurrency = cfg.BatchSize
	}
	if cfg.MaxConcurrency < 0 {
		return nil, errors.New("max concurrency must be positive")
	}
	if cfg.PollInterval <= 0 {
		return nil, errors.New("poll interval must be positive")
	}
	if cfg.LeaseDuration <= 0 {
		return nil, errors.New("lease duration must be positive")
	}
	if cfg.HandlerTimeout <= 0 || cfg.HandlerTimeout >= cfg.LeaseDuration {
		return nil, errors.New("handler timeout must be positive and strictly less than lease duration")
	}
	if cfg.ShutdownGrace <= 0 || cfg.ShutdownGrace >= cfg.LeaseDuration {
		return nil, errors.New("shutdown grace must be positive and strictly less than lease duration")
	}
	cfg.Retry = cfg.Retry.normalized()
	if cfg.NotifyEnabled {
		if cfg.NotifyChannel == "" {
			cfg.NotifyChannel = DefaultNotifyChannel
		}
		if err := validateNotifyChannel(cfg.NotifyChannel); err != nil {
			return nil, err
		}
		if cfg.NotifyReconnectBase <= 0 {
			cfg.NotifyReconnectBase = defaultNotifyReconnectBase
		}
		if cfg.NotifyReconnectMax <= 0 {
			cfg.NotifyReconnectMax = defaultNotifyReconnectMax
		}
		if cfg.NotifyReconnectMax < cfg.NotifyReconnectBase {
			cfg.NotifyReconnectMax = cfg.NotifyReconnectBase
		}
		if connect == nil {
			return nil, errors.New("outbox notify connector is required when notify is enabled")
		}
	}

	return &Worker{
		store:          store,
		registry:       registry,
		logger:         logger,
		metrics:        metricsRecorder,
		cfg:            cfg,
		notifyConnect:  connect,
		tracerProvider: cfg.TracerProvider,
	}, nil
}

func (w *Worker) tracer() trace.Tracer {
	if w.tracerProvider != nil {
		return w.tracerProvider.Tracer(tracerName)
	}
	return otel.GetTracerProvider().Tracer(tracerName)
}

// Run polls and dispatches outbox events until ctx is canceled.
// It never claims events while no handlers are registered, never exceeds
// MaxConcurrency active handlers, waits up to ShutdownGrace for in-flight
// handlers to finish on cancellation, and then cancels any remaining handlers.
func (w *Worker) Run(ctx context.Context) error {
	handlerBaseCtx, cancelHandlers := context.WithCancel(context.Background())
	defer cancelHandlers()

	var wg sync.WaitGroup
	slotReleased := make(chan struct{}, w.cfg.MaxConcurrency)
	inFlight := 0

	drainSlots := func() {
		for {
			select {
			case <-slotReleased:
				inFlight--
			default:
				return
			}
		}
	}

	defer func() {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		timer := time.NewTimer(w.cfg.ShutdownGrace)
		defer timer.Stop()

		select {
		case <-done:
			w.logger.Info("outbox worker drained in-flight handlers", "worker_id", w.cfg.WorkerID)
		case <-timer.C:
			w.logger.Warn("outbox worker shutdown grace expired; canceling in-flight handlers",
				"worker_id", w.cfg.WorkerID,
				"grace", w.cfg.ShutdownGrace.String(),
			)
			cancelHandlers()
			<-done
		}
	}()

	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()

	var wakeup <-chan struct{}
	if w.cfg.NotifyEnabled && w.notifyConnect != nil {
		wakeupCh := make(chan struct{}, 1)
		wakeup = wakeupCh
		listenerCtx, cancelListener := context.WithCancel(ctx)
		var listenerWG sync.WaitGroup
		listenerWG.Add(1)
		go func() {
			defer listenerWG.Done()
			runNotifyListener(
				listenerCtx,
				w.notifyConnect,
				w.cfg.NotifyChannel,
				w.cfg.NotifyReconnectBase,
				w.cfg.NotifyReconnectMax,
				w.cfg.WorkerID,
				w.logger,
				wakeupCh,
			)
		}()
		defer func() {
			cancelListener()
			listenerWG.Wait()
		}()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		// Do not claim or consume events while no handlers are registered.
		if w.registry.Len() == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
			continue
		}

		drainSlots()
		available := w.cfg.MaxConcurrency - inFlight
		if available <= 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-slotReleased:
				inFlight--
			}
			continue
		}

		limit := w.cfg.BatchSize
		if limit > available {
			limit = available
		}

		claimCtx, claimSpan := w.tracer().Start(
			ctx,
			"outbox.claim",
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(
				attribute.String("messaging.system", "postgresql"),
				attribute.String("messaging.destination.name", "outbox_events"),
				attribute.String("messaging.operation.name", "claim"),
				attribute.Int("outbox.batch_size", limit),
			),
		)
		events, err := w.store.ClaimBatch(claimCtx, w.cfg.WorkerID, w.cfg.LeaseDuration, limit)
		claimSpanCtx := claimSpan.SpanContext()
		if err != nil {
			claimSpan.SetStatus(codes.Error, "claim_failed")
			claimSpan.End()
			if ctx.Err() != nil {
				return nil
			}
			w.metrics.IncOutboxClaimErrors()
			w.logger.Error("outbox claim failed", "worker_id", w.cfg.WorkerID, "error", err)
			if !sleepContext(ctx, w.cfg.PollInterval) {
				return nil
			}
			continue
		}
		w.metrics.AddOutboxClaimed(len(events))
		claimSpan.SetAttributes(attribute.Int("outbox.claimed_count", len(events)))
		claimSpan.End()

		if len(events) == 0 {
			if !waitForWakeup(ctx, ticker.C, wakeup) {
				return nil
			}
			continue
		}

		for _, event := range events {
			inFlight++
			wg.Add(1)
			go func(ev Event, linkCtx trace.SpanContext) {
				defer func() {
					slotReleased <- struct{}{}
					wg.Done()
				}()
				w.processOne(handlerBaseCtx, linkCtx, ev)
			}(event, claimSpanCtx)
		}
	}
}

func (w *Worker) processOne(baseCtx context.Context, claimSpanCtx trace.SpanContext, event Event) {
	start := time.Now()
	w.metrics.IncOutboxInFlight()
	defer w.metrics.DecOutboxInFlight()

	// Restore persisted W3C trace context onto baseCtx while keeping baseCtx's cancellation.
	restoredCtx, res := tracing.ContextWithTraceContext(baseCtx, tracing.TraceContext{
		Traceparent: event.Traceparent,
		Tracestate:  event.Tracestate,
	})
	if res.InvalidTraceparent || res.InvalidTracestate {
		w.logger.Warn("ignored invalid persisted W3C trace context",
			"event_type", event.EventType,
			"invalid_traceparent", res.InvalidTraceparent,
			"invalid_tracestate", res.InvalidTracestate,
		)
	}

	processOpts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "postgresql"),
			attribute.String("messaging.destination.name", "outbox_events"),
			attribute.String("messaging.operation.name", "process"),
			attribute.String("outbox.event_type", event.EventType),
			attribute.Int("outbox.attempt", event.Attempts),
			attribute.Bool("outbox.has_parent_trace", res.HasRemoteContext),
		),
	}
	if res.InvalidTraceparent || res.InvalidTracestate {
		processOpts = append(processOpts, trace.WithAttributes(attribute.Bool("outbox.trace_header_invalid", true)))
	}
	if claimSpanCtx.IsValid() {
		processOpts = append(processOpts, trace.WithLinks(trace.Link{SpanContext: claimSpanCtx}))
	}

	processCtx, processSpan := w.tracer().Start(restoredCtx, "outbox.process", processOpts...)
	defer processSpan.End()

	handler, ok := w.registry.Lookup(event.EventType)
	handlerCtx, handlerSpan := w.tracer().Start(
		processCtx,
		"outbox.handler",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("messaging.system", "postgresql"),
			attribute.String("messaging.destination.name", "outbox_events"),
			attribute.String("messaging.operation.name", "handle"),
			attribute.String("outbox.event_type", event.EventType),
			attribute.Int("outbox.attempt", event.Attempts),
		),
	)
	var handleErr error
	if !ok {
		handleErr = fmt.Errorf("%w: %s", ErrNoHandler, event.EventType)
		handlerSpan.SetStatus(codes.Error, "no_handler")
		processSpan.SetStatus(codes.Error, "no_handler")
	} else {
		execCtx, cancel := context.WithTimeout(handlerCtx, w.cfg.HandlerTimeout)
		handleErr = handler.Handle(execCtx, event)
		cancel()
		if handleErr != nil {
			handlerSpan.SetStatus(codes.Error, "handler_failed")
			processSpan.SetStatus(codes.Error, "handler_failed")
		}
	}
	handlerSpan.End()

	// Use a bounded background context for Ack/Fail so graceful shutdown can persist outcomes,
	// while carrying forward the process span context so outcome spans remain linked in the trace.
	outcomeBaseCtx := trace.ContextWithSpanContext(context.Background(), processSpan.SpanContext())
	ackCtx, cancelAck := context.WithTimeout(outcomeBaseCtx, 5*time.Second)
	defer cancelAck()

	if handleErr == nil {
		spanCtx, ackSpan := w.tracer().Start(
			ackCtx,
			"outbox.ack",
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(
				attribute.String("messaging.system", "postgresql"),
				attribute.String("messaging.destination.name", "outbox_events"),
				attribute.String("messaging.operation.name", "ack"),
				attribute.String("outbox.event_type", event.EventType),
				attribute.Int("outbox.attempt", event.Attempts),
			),
		)
		defer ackSpan.End()

		if err := w.store.Ack(spanCtx, event); err != nil {
			if errors.Is(err, ErrLeaseLost) {
				ackSpan.SetAttributes(attribute.String("outbox.outcome", "lease_lost"))
				ackSpan.SetStatus(codes.Error, "lease_lost")
				w.metrics.RecordOutboxOutcome(metricOutcomeLeaseLost, time.Since(start))
				w.logger.Warn("outbox ack skipped; lease lost", "event_id", event.ID, "worker_id", w.cfg.WorkerID, "attempts", event.Attempts)
				return
			}
			ackSpan.SetAttributes(attribute.String("outbox.outcome", "error"))
			ackSpan.SetStatus(codes.Error, "ack_failed")
			w.metrics.RecordOutboxOutcome(metricOutcomeStoreError, time.Since(start))
			w.logger.Error("outbox ack failed", "event_id", event.ID, "worker_id", w.cfg.WorkerID, "error", err)
			return
		}
		ackSpan.SetAttributes(attribute.String("outbox.outcome", "succeeded"))
		w.metrics.RecordOutboxOutcome(metricOutcomeSucceeded, time.Since(start))
		return
	}

	failCtx, failSpan := w.tracer().Start(
		ackCtx,
		"outbox.failure",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("messaging.system", "postgresql"),
			attribute.String("messaging.destination.name", "outbox_events"),
			attribute.String("messaging.operation.name", "failure"),
			attribute.String("outbox.event_type", event.EventType),
			attribute.Int("outbox.attempt", event.Attempts),
		),
	)
	defer failSpan.End()

	nextAttemptAt := time.Now().UTC().Add(w.cfg.Retry.NextDelay(event.Attempts))
	status, err := w.store.Fail(failCtx, event, handleErr, nextAttemptAt)
	if err != nil {
		if errors.Is(err, ErrLeaseLost) {
			failSpan.SetAttributes(attribute.String("outbox.outcome", "lease_lost"))
			failSpan.SetStatus(codes.Error, "lease_lost")
			w.metrics.RecordOutboxOutcome(metricOutcomeLeaseLost, time.Since(start))
			w.logger.Warn("outbox fail update skipped; lease lost", "event_id", event.ID, "worker_id", w.cfg.WorkerID, "attempts", event.Attempts)
			return
		}
		failSpan.SetAttributes(attribute.String("outbox.outcome", "error"))
		failSpan.SetStatus(codes.Error, "fail_update_failed")
		w.metrics.RecordOutboxOutcome(metricOutcomeStoreError, time.Since(start))
		w.logger.Error("outbox fail update failed", "event_id", event.ID, "worker_id", w.cfg.WorkerID, "error", err)
		return
	}
	failSpan.SetAttributes(attribute.String("outbox.outcome", string(status)))

	outcome := metricOutcomeFailed
	if status == StatusDeadLetter {
		outcome = metricOutcomeDeadLetter
	}
	w.metrics.RecordOutboxOutcome(outcome, time.Since(start))

	w.logger.Warn("outbox event failed",
		"event_id", event.ID,
		"event_type", event.EventType,
		"attempts", event.Attempts,
		"max_attempts", event.MaxAttempts,
		"next_status", status,
		"error", sanitizeError(handleErr),
	)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
