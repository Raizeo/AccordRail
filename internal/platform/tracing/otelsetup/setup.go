package otelsetup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/config"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	exportTimeout   = 5 * time.Second
	shutdownTimeout = 5 * time.Second
)

// Result holds the initialized TracerProvider and its shutdown hook.
type Result struct {
	TracerProvider trace.TracerProvider
	Shutdown       func(context.Context) error
	Enabled        bool
}

func noopResult() Result {
	return Result{
		TracerProvider: noop.NewTracerProvider(),
		Shutdown:       func(context.Context) error { return nil },
		Enabled:        false,
	}
}

// Setup configures an OpenTelemetry TracerProvider backed by OTLP/HTTP when tracing
// is enabled. When disabled or unconfigured, it returns a no-op provider without
// failing startup. Callers should log any returned error and continue with the
// returned no-op Result so exporter issues cannot break business behavior.
func Setup(ctx context.Context, cfg config.TracingConfig, defaultServiceName, environment string, logger *slog.Logger) (Result, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if !cfg.Enabled {
		return noopResult(), nil
	}
	if strings.TrimSpace(cfg.OTLPEndpoint) == "" {
		logger.Warn("tracing enabled without OTEL_EXPORTER_OTLP_ENDPOINT; using no-op tracer")
		return noopResult(), nil
	}

	parsed, err := url.Parse(strings.TrimSpace(cfg.OTLPEndpoint))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return noopResult(), errors.New("invalid OTEL_EXPORTER_OTLP_ENDPOINT")
	}

	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpoint(parsed.Host),
		otlptracehttp.WithTimeout(exportTimeout),
	}
	if parsed.Scheme == "http" {
		opts = append(opts, otlptracehttp.WithInsecure())
	}
	if parsed.Path != "" && parsed.Path != "/" {
		opts = append(opts, otlptracehttp.WithURLPath(parsed.Path))
	}
	exporter, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return noopResult(), fmt.Errorf("create OTLP trace exporter: %w", err)
	}

	return SetupWithExporter(cfg, defaultServiceName, environment, exporter, logger)
}

// SetupWithExporter builds a TracerProvider using the supplied SpanExporter.
// It registers the provider and W3C Trace Context propagator globally and installs
// a safe error handler that never logs raw payloads, headers, or credentials.
func SetupWithExporter(cfg config.TracingConfig, defaultServiceName, environment string, exporter sdktrace.SpanExporter, logger *slog.Logger) (Result, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if !cfg.Enabled {
		return noopResult(), nil
	}
	if exporter == nil {
		return noopResult(), errors.New("trace exporter is required when tracing is enabled")
	}

	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = defaultServiceName
	}
	ratio := cfg.SampleRatio
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}

	attrs := []attribute.KeyValue{
		attribute.String("service.name", serviceName),
	}
	if env := strings.TrimSpace(environment); env != "" {
		attrs = append(attrs, attribute.String("deployment.environment", env))
	}

	res := resource.NewSchemaless(attrs...)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithBatcher(exporter, sdktrace.WithExportTimeout(exportTimeout)),
	)

	// Guard against exporter failures leaking sensitive details or crashing handlers.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(_ error) {
		logger.Warn("opentelemetry exporter error", "service", serviceName)
	}))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	otel.SetTracerProvider(tp)

	shutdown := func(ctx context.Context) error {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
		}
		return tp.Shutdown(ctx)
	}

	return Result{
		TracerProvider: tp,
		Shutdown:       shutdown,
		Enabled:        true,
	}, nil
}
