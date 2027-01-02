package otelsetup

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Raizeo/AccordRail/internal/platform/config"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type failingExporter struct {
	exportErr   error
	shutdownErr error
	calls       atomic.Int32
}

func (f *failingExporter) ExportSpans(_ context.Context, _ []sdktrace.ReadOnlySpan) error {
	f.calls.Add(1)
	return f.exportErr
}

func (f *failingExporter) Shutdown(_ context.Context) error {
	return f.shutdownErr
}

func TestSetupDisabledReturnsNoop(t *testing.T) {
	res, err := Setup(context.Background(), config.TracingConfig{Enabled: false}, "accordrail-api", "test", nil)
	if err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	if res.Enabled {
		t.Fatal("Result.Enabled = true when disabled, want false")
	}
	_, span := res.TracerProvider.Tracer("test").Start(context.Background(), "noop-span")
	defer span.End()
	if span.SpanContext().IsValid() {
		t.Fatal("expected invalid SpanContext from no-op tracer")
	}
	if err := res.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestSetupEnabledWithoutEndpointFallsBackToNoop(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))

	res, err := Setup(context.Background(), config.TracingConfig{Enabled: true, OTLPEndpoint: ""}, "accordrail-api", "test", logger)
	if err != nil {
		t.Fatalf("Setup() error = %v, want nil fallback", err)
	}
	if res.Enabled {
		t.Fatal("Result.Enabled = true without endpoint, want false")
	}
	if !strings.Contains(logs.String(), "no-op") {
		t.Fatalf("expected warning about no-op fallback, got %s", logs.String())
	}
}

func TestSetupWithExporterExportsResourceAndSpans(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevErr := otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		otel.SetErrorHandler(prevErr)
	})

	exp := tracetest.NewInMemoryExporter()
	cfg := config.TracingConfig{
		Enabled:     true,
		SampleRatio: 1.0,
	}
	res, err := SetupWithExporter(cfg, "accordrail-api", "staging", exp, nil)
	if err != nil {
		t.Fatalf("SetupWithExporter() error = %v", err)
	}
	if !res.Enabled {
		t.Fatal("Result.Enabled = false, want true")
	}

	_, span := res.TracerProvider.Tracer("test").Start(context.Background(), "op")
	span.End()

	if tp, ok := res.TracerProvider.(*sdktrace.TracerProvider); ok {
		if err := tp.ForceFlush(context.Background()); err != nil {
			t.Fatalf("ForceFlush() error = %v", err)
		}
	}
	spans := exp.GetSpans()
	if err := res.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("exported spans = %d, want 1", len(spans))
	}
	attrs := map[string]string{}
	for _, kv := range spans[0].Resource.Attributes() {
		attrs[string(kv.Key)] = kv.Value.AsString()
	}
	if attrs["service.name"] != "accordrail-api" {
		t.Fatalf("service.name = %q, want accordrail-api", attrs["service.name"])
	}
	if attrs["deployment.environment"] != "staging" {
		t.Fatalf("deployment.environment = %q, want staging", attrs["deployment.environment"])
	}
}

func TestSetupWithFailingExporterFailsGracefullyWithoutLeakingSecrets(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevErr := otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		otel.SetErrorHandler(prevErr)
	})

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	exp := &failingExporter{
		exportErr:   errors.New("collector down token=super-secret-value"),
		shutdownErr: errors.New("shutdown failed"),
	}

	res, err := SetupWithExporter(config.TracingConfig{Enabled: true, SampleRatio: 1.0}, "accordrail-worker", "test", exp, logger)
	if err != nil {
		t.Fatalf("SetupWithExporter() error = %v", err)
	}

	_, span := res.TracerProvider.Tracer("test").Start(context.Background(), "business-op", trace.WithSpanKind(trace.SpanKindInternal))
	span.End()

	// Shutdown returns the flush error so entrypoint can warn without breaking exit.
	if err := res.Shutdown(context.Background()); err == nil {
		t.Fatal("Shutdown() error = nil, want exporter shutdown error")
	}
	if exp.calls.Load() == 0 {
		t.Fatal("expected exporter ExportSpans to be called")
	}
	if strings.Contains(logs.String(), "super-secret-value") {
		t.Fatalf("error handler leaked secret into logs: %s", logs.String())
	}
}

func TestSetupDefaultsOTLPPathToV1Traces(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevErr := otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		otel.SetErrorHandler(prevErr)
	})

	var gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res, err := Setup(context.Background(), config.TracingConfig{
		Enabled:      true,
		OTLPEndpoint: srv.URL,
		SampleRatio:  1.0,
	}, "accordrail-api", "test", nil)
	if err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	if !res.Enabled {
		t.Fatal("Result.Enabled = false, want true")
	}

	_, span := res.TracerProvider.Tracer("test").Start(context.Background(), "health-check")
	span.End()

	if err := res.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if got, _ := gotPath.Load().(string); got != "/v1/traces" {
		t.Fatalf("OTLP export path = %q, want /v1/traces", got)
	}
}
