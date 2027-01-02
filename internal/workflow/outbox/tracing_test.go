package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/tracing"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

type tracingFakeStore struct {
	events   []Event
	ackErr   error
	failErr  error
	claimErr error
	acked    bool
	failed   bool
}

func (s *tracingFakeStore) ClaimBatch(_ context.Context, _ string, _ time.Duration, _ int) ([]Event, error) {
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	if len(s.events) == 0 {
		return nil, nil
	}
	out := s.events
	s.events = nil
	return out, nil
}

func (s *tracingFakeStore) Ack(_ context.Context, _ Event) error {
	if s.ackErr != nil {
		return s.ackErr
	}
	s.acked = true
	return nil
}

func (s *tracingFakeStore) Fail(_ context.Context, _ Event, _ error, _ time.Time) (Status, error) {
	if s.failErr != nil {
		return "", s.failErr
	}
	s.failed = true
	return StatusFailed, nil
}

func TestResolveTraceContextForEnqueue(t *testing.T) {
	const (
		validTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		validTS = "vendor=abc"
	)

	// 1. Captures trace context from ctx when event fields are empty.
	ctxWithTrace, _ := tracing.ContextWithTraceContext(context.Background(), tracing.TraceContext{
		Traceparent: validTP,
		Tracestate:  validTS,
	})
	got := resolveTraceContextForEnqueue(ctxWithTrace, NewEvent{})
	if got.Traceparent != validTP || got.Tracestate != validTS {
		t.Fatalf("resolve from ctx = %+v, want %q / %q", got, validTP, validTS)
	}

	// 2. Explicit valid fields override ctx.
	const otherTP = "00-11111111111111111111111111111111-2222222222222222-01"
	got = resolveTraceContextForEnqueue(ctxWithTrace, NewEvent{Traceparent: otherTP})
	if got.Traceparent != otherTP || got.Tracestate != "" {
		t.Fatalf("resolve explicit = %+v, want %q / empty", got, otherTP)
	}

	// 3. Explicit invalid field is dropped to empty (never fails business tx or silently uses ctx).
	got = resolveTraceContextForEnqueue(ctxWithTrace, NewEvent{Traceparent: "bad-traceparent"})
	if !got.IsEmpty() {
		t.Fatalf("resolve invalid explicit = %+v, want empty", got)
	}

	// 4. Empty ctx and empty event returns empty.
	got = resolveTraceContextForEnqueue(context.Background(), NewEvent{})
	if !got.IsEmpty() {
		t.Fatalf("resolve empty = %+v, want empty", got)
	}
}

func TestWorkerPropagatesTraceContextAcrossRestartBoundary(t *testing.T) {
	// Simulate API request span creating trace context to persist in outbox row.
	apiExp := tracetest.NewInMemoryExporter()
	apiTP := sdktrace.NewTracerProvider(sdktrace.WithSyncer(apiExp))
	t.Cleanup(func() { _ = apiTP.Shutdown(context.Background()) })

	apiCtx, apiSpan := apiTP.Tracer("api").Start(context.Background(), "POST /agreements")
	persisted := tracing.FromContext(apiCtx)
	apiSpan.End()

	if persisted.IsEmpty() {
		t.Fatal("expected non-empty persisted traceparent from API span")
	}

	// Simulate separate worker process after restart with its own TracerProvider.
	workerExp := tracetest.NewInMemoryExporter()
	workerTP := sdktrace.NewTracerProvider(sdktrace.WithSyncer(workerExp))
	t.Cleanup(func() { _ = workerTP.Shutdown(context.Background()) })

	orgID := "org-sensitive-uuid"
	lockedBy := "worker-restart-1"
	store := &tracingFakeStore{
		events: []Event{
			{
				ID:             "ev-sensitive-uuid",
				OrganizationID: &orgID,
				EventType:      "agreement.created",
				AggregateType:  "agreement",
				AggregateID:    "agg-sensitive-uuid",
				IdempotencyKey: "idem-sensitive-key",
				Payload:        json.RawMessage(`{"secret":"payload-value"}`),
				Traceparent:    persisted.Traceparent,
				Tracestate:     persisted.Tracestate,
				Status:         StatusProcessing,
				Attempts:       1,
				MaxAttempts:    3,
				LockedBy:       &lockedBy,
			},
		},
	}

	reg := NewRegistry()
	var handlerTraceID string
	done := make(chan struct{})
	_ = reg.Register("agreement.created", HandlerFunc(func(ctx context.Context, _ Event) error {
		handlerTraceID = trace.SpanContextFromContext(ctx).TraceID().String()
		close(done)
		return nil
	}))

	cfg := Config{
		WorkerID:       "w-restart",
		BatchSize:      4,
		MaxConcurrency: 2,
		PollInterval:   5 * time.Millisecond,
		LeaseDuration:  500 * time.Millisecond,
		HandlerTimeout: 400 * time.Millisecond,
		ShutdownGrace:  400 * time.Millisecond,
		Retry:          DefaultRetryPolicy(),
		TracerProvider: workerTP,
	}
	w, err := newWorker(store, reg, nil, cfg)
	if err != nil {
		t.Fatalf("newWorker() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- w.Run(ctx) }()

	<-done
	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	wantTraceID := apiSpan.SpanContext().TraceID().String()
	if handlerTraceID != wantTraceID {
		t.Fatalf("handler traceID = %s, want %s", handlerTraceID, wantTraceID)
	}

	spansByName := map[string]tracetest.SpanStub{}
	var claimSpan tracetest.SpanStub
	var foundClaimWithEvent bool
	for _, sp := range workerExp.GetSpans() {
		if sp.Name == "outbox.claim" {
			for _, kv := range sp.Attributes {
				if kv.Key == "outbox.claimed_count" && kv.Value.AsInt64() == 1 {
					claimSpan = sp
					foundClaimWithEvent = true
				}
			}
		} else {
			spansByName[sp.Name] = sp
		}
		for _, kv := range sp.Attributes {
			val := kv.Value.Emit()
			for _, forbidden := range []string{orgID, "ev-sensitive-uuid", "agg-sensitive-uuid", "idem-sensitive-key", "payload-value"} {
				if strings.Contains(val, forbidden) {
					t.Fatalf("span %s leaked sensitive/high-cardinality value %q in %s=%s", sp.Name, forbidden, kv.Key, val)
				}
			}
		}
	}

	if !foundClaimWithEvent {
		t.Fatal("missing outbox.claim span with outbox.claimed_count=1")
	}
	for _, name := range []string{"outbox.process", "outbox.handler", "outbox.ack"} {
		if _, ok := spansByName[name]; !ok {
			t.Fatalf("missing expected span %q", name)
		}
	}

	processSpan := spansByName["outbox.process"]
	handlerSpan := spansByName["outbox.handler"]
	ackSpan := spansByName["outbox.ack"]

	if processSpan.SpanContext.TraceID().String() != wantTraceID {
		t.Fatalf("outbox.process traceID = %s, want %s", processSpan.SpanContext.TraceID(), wantTraceID)
	}
	if processSpan.Parent.SpanID() != apiSpan.SpanContext().SpanID() {
		t.Fatalf("outbox.process parent = %s, want API span %s", processSpan.Parent.SpanID(), apiSpan.SpanContext().SpanID())
	}
	if len(processSpan.Links) != 1 || processSpan.Links[0].SpanContext.SpanID() != claimSpan.SpanContext.SpanID() {
		t.Fatalf("expected outbox.process to link to outbox.claim span %s, got %+v", claimSpan.SpanContext.SpanID(), processSpan.Links)
	}
	if handlerSpan.SpanContext.TraceID().String() != wantTraceID || handlerSpan.Parent.SpanID() != processSpan.SpanContext.SpanID() {
		t.Fatalf("outbox.handler not parented to outbox.process")
	}
	if ackSpan.SpanContext.TraceID().String() != wantTraceID || ackSpan.Parent.SpanID() != processSpan.SpanContext.SpanID() {
		t.Fatalf("outbox.ack not parented to outbox.process")
	}
}

func TestWorkerFailureAndInvalidTraceContextSemantics(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))

	lockedBy := "worker-fail"
	store := &tracingFakeStore{
		events: []Event{
			{
				ID:             "ev-fail-1",
				EventType:      "test.fail",
				AggregateType:  "test",
				AggregateID:    "agg-1",
				IdempotencyKey: "idem-1",
				Payload:        json.RawMessage(`{}`),
				Traceparent:    "malformed-raw-secret-header",
				Status:         StatusProcessing,
				Attempts:       1,
				MaxAttempts:    3,
				LockedBy:       &lockedBy,
			},
		},
	}

	reg := NewRegistry()
	_ = reg.Register("test.fail", HandlerFunc(func(context.Context, Event) error {
		return errors.New("boom token=never-leak-this")
	}))

	cfg := Config{
		WorkerID:       "w-fail",
		BatchSize:      1,
		MaxConcurrency: 1,
		PollInterval:   5 * time.Millisecond,
		LeaseDuration:  500 * time.Millisecond,
		HandlerTimeout: 400 * time.Millisecond,
		ShutdownGrace:  400 * time.Millisecond,
		Retry:          DefaultRetryPolicy(),
		TracerProvider: tp,
	}
	w, err := newWorker(store, reg, logger, cfg)
	if err != nil {
		t.Fatalf("newWorker() error = %v", err)
	}

	w.processOne(context.Background(), trace.SpanContext{}, store.events[0])

	if strings.Contains(logs.String(), "malformed-raw-secret-header") {
		t.Fatalf("raw invalid traceparent leaked in logs: %s", logs.String())
	}

	spansByName := map[string]tracetest.SpanStub{}
	for _, sp := range exp.GetSpans() {
		spansByName[sp.Name] = sp
		if strings.Contains(sp.Status.Description, "never-leak-this") {
			t.Fatalf("span %s leaked raw error in status description: %q", sp.Name, sp.Status.Description)
		}
	}

	proc := spansByName["outbox.process"]
	if proc.Parent.IsValid() {
		t.Fatal("expected local root span when persisted traceparent is invalid")
	}
	handler := spansByName["outbox.handler"]
	if handler.Status.Code != codes.Error || handler.Status.Description != "handler_failed" {
		t.Fatalf("handler status = %+v, want Error/handler_failed", handler.Status)
	}
	if _, ok := spansByName["outbox.failure"]; !ok {
		t.Fatal("expected outbox.failure span on handler error")
	}
}

func TestWorkerDisabledTracingNoop(t *testing.T) {
	lockedBy := "worker-noop"
	store := &tracingFakeStore{
		events: []Event{
			{
				ID:             "ev-noop",
				EventType:      "test.noop",
				AggregateType:  "test",
				AggregateID:    "agg-noop",
				IdempotencyKey: "idem-noop",
				Payload:        json.RawMessage(`{}`),
				Traceparent:    "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
				Status:         StatusProcessing,
				Attempts:       1,
				MaxAttempts:    3,
				LockedBy:       &lockedBy,
			},
		},
	}

	reg := NewRegistry()
	called := false
	_ = reg.Register("test.noop", HandlerFunc(func(context.Context, Event) error {
		called = true
		return nil
	}))

	cfg := DefaultConfig()
	cfg.TracerProvider = noop.NewTracerProvider()
	w, err := newWorker(store, reg, nil, cfg)
	if err != nil {
		t.Fatalf("newWorker() error = %v", err)
	}

	w.processOne(context.Background(), trace.SpanContext{}, store.events[0])
	if !called || !store.acked {
		t.Fatalf("expected handler called (%v) and acked (%v) with no-op tracer", called, store.acked)
	}
}
