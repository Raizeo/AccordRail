package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Raizeo/AccordRail/internal/platform/metrics"
	"github.com/Raizeo/AccordRail/internal/platform/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/Raizeo/AccordRail/internal/platform/httpapi"

// Pinger checks readiness of an underlying dependency such as PostgreSQL.
type Pinger interface {
	Ping(context.Context) error
}

// Options configures optional API server capabilities.
type Options struct {
	MetricsEnabled bool
	Metrics        *metrics.Registry
	TracerProvider trace.TracerProvider
	Logger         *slog.Logger
}

// NewServer builds the initial operational API surface without optional metrics.
func NewServer(pool Pinger) *http.Server {
	return NewServerWithOptions(pool, Options{})
}

// NewServerWithOptions builds the operational API surface with optional metrics and tracing instrumentation.
func NewServerWithOptions(pool Pinger, opts Options) *http.Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return newServerWithOptions(pool, logger, opts)
}

// NewServerWithTracing builds the operational API surface with explicit tracing
// and logging dependencies. Passing a nil TracerProvider falls back to the global
// provider (which is a no-op when tracing is disabled).
func NewServerWithTracing(pool Pinger, tp trace.TracerProvider, logger *slog.Logger) *http.Server {
	return NewServerWithOptions(pool, Options{
		TracerProvider: tp,
		Logger:         logger,
	})
}

func newServer(pool Pinger, logger *slog.Logger) *http.Server {
	return newServerWithOptions(pool, logger, Options{})
}

func newServerWithOptions(pool Pinger, logger *slog.Logger, opts Options) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if pool == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	var inner http.Handler = interceptMuxErrors(mux)
	if opts.MetricsEnabled && opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics.Handler())
		inner = observeHTTP(opts.Metrics, mux, inner)
	}

	handler := securityHeaders(recoverPanic(logger)(requestID(TraceMiddleware(opts.TracerProvider, logger, inner))))
	return &http.Server{
		Addr:              "",
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// TraceMiddleware extracts W3C Trace Context headers (traceparent / tracestate)
// and wraps the request in a server span using only bounded, non-sensitive attributes.
// Invalid or malformed trace headers are safely ignored without rejecting the request
// or logging raw header values.
func TraceMiddleware(tp trace.TracerProvider, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider := tp
		if provider == nil {
			provider = otel.GetTracerProvider()
		}
		tracer := provider.Tracer(tracerName)

		extractedCtx, res := tracing.ExtractHTTP(r.Context(), r.Header)
		if (res.InvalidTraceparent || res.InvalidTracestate) && logger != nil {
			logger.Warn("ignored invalid W3C trace context header",
				"invalid_traceparent", res.InvalidTraceparent,
				"invalid_tracestate", res.InvalidTracestate,
			)
		}

		ctx, span := tracer.Start(
			extractedCtx,
			r.Method,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("http.request.method", r.Method)),
		)
		defer span.End()

		trackedReq := r.WithContext(ctx)
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, trackedReq)

		if route := routeFromPattern(trackedReq.Pattern); route != "" {
			span.SetName(trackedReq.Method + " " + route)
			span.SetAttributes(attribute.String("http.route", route))
		}
		span.SetAttributes(attribute.Int("http.response.status_code", rec.status))
		if rec.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, "http_server_error")
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if !sr.wroteHeader {
		sr.status = http.StatusOK
		sr.wroteHeader = true
	}
	return sr.ResponseWriter.Write(b)
}

// Unwrap exposes the underlying ResponseWriter to http.ResponseController.
func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func observeHTTP(reg *metrics.Registry, mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip recording GET/HEAD scrape requests to avoid recursive or misleading API traffic metrics.
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		_, pattern := mux.Handler(r)
		next.ServeHTTP(rec, r)
		reg.RecordHTTPRequest(r.Method, routeLabel(pattern), rec.status, time.Since(start))
	})
}

func routeLabel(pattern string) string {
	switch pattern {
	case "GET /healthz":
		return "/healthz"
	case "GET /readyz":
		return "/readyz"
	default:
		return metrics.RouteUnmatched
	}
}

func routeFromPattern(pattern string) string {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return ""
	}
	if idx := strings.IndexByte(pattern, ' '); idx >= 0 && idx+1 < len(pattern) {
		return strings.TrimSpace(pattern[idx+1:])
	}
	return pattern
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A caller-provided correlation value is echoed for diagnostics only. It is not
		// treated as an identity, authorization input, or trusted log field.
		if id := r.Header.Get("X-Request-ID"); isValidRequestID(id) {
			w.Header().Set("X-Request-ID", id)
		}
		next.ServeHTTP(w, r)
	})
}

func isValidRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' && c != '.' && c != ':' {
			return false
		}
	}
	return true
}
