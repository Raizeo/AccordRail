package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/Raizeo/AccordRail/internal/authz"
	"github.com/Raizeo/AccordRail/internal/platform/metrics"
)

// Pinger checks readiness of an underlying dependency such as PostgreSQL.
type Pinger interface {
	Ping(context.Context) error
}

// Options configures optional API server capabilities.
type Options struct {
	MetricsEnabled bool
	Metrics        *metrics.Registry

	// Agreements and ReconciliationRuns mount their /api/v1 routes when set.
	Agreements         AgreementService
	ReconciliationRuns ReconciliationStore
	// Without both Authenticator and Policy, /api/v1 routes answer 401.
	Authenticator Authenticator
	Policy        authz.Policy
}

// NewServer builds the initial operational API surface without optional metrics.
func NewServer(pool Pinger) *http.Server {
	return NewServerWithOptions(pool, Options{})
}

// NewServerWithOptions builds the operational API surface with optional metrics instrumentation.
func NewServerWithOptions(pool Pinger, opts Options) *http.Server {
	return newServerWithOptions(pool, slog.Default(), opts)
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

	v1 := api{logger: logger, authn: opts.Authenticator, policy: opts.Policy}
	if opts.Agreements != nil {
		mux.Handle("POST /api/v1/agreements", v1.authenticated(v1.createAgreement(opts.Agreements)))
		mux.Handle("GET /api/v1/agreements/{id}", v1.authenticated(v1.getAgreement(opts.Agreements)))
	}
	if opts.ReconciliationRuns != nil {
		mux.Handle("POST /api/v1/reconciliation-runs", v1.authenticated(v1.createReconciliationRun(opts.ReconciliationRuns)))
		mux.Handle("GET /api/v1/reconciliation-runs/{id}", v1.authenticated(v1.getReconciliationRun(opts.ReconciliationRuns)))
	}

	var inner http.Handler = interceptMuxErrors(mux)
	if opts.MetricsEnabled && opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics.Handler())
		inner = observeHTTP(opts.Metrics, mux, inner)
	}

	handler := securityHeaders(recoverPanic(logger)(requestID(inner)))
	return &http.Server{
		Addr:              "",
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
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
	case "POST /api/v1/agreements":
		return "/api/v1/agreements"
	case "GET /api/v1/agreements/{id}":
		return "/api/v1/agreements/{id}"
	case "POST /api/v1/reconciliation-runs":
		return "/api/v1/reconciliation-runs"
	case "GET /api/v1/reconciliation-runs/{id}":
		return "/api/v1/reconciliation-runs/{id}"
	default:
		return metrics.RouteUnmatched
	}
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
