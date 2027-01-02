package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Raizeo/AccordRail/internal/platform/logging"
	"github.com/Raizeo/AccordRail/internal/platform/metrics"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

type stubPinger struct {
	err error
}

func (s stubPinger) Ping(context.Context) error {
	return s.err
}

func TestHealthz(t *testing.T) {
	srv := NewServer(stubPinger{})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want %d", rec.Code, http.StatusOK)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json prefix", ct)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body["status"] != "ok" {
		t.Fatalf("status = %q, want ok", body["status"])
	}
}

func TestReadyz(t *testing.T) {
	tests := []struct {
		name       string
		pinger     Pinger
		wantCode   int
		wantStatus string
	}{
		{name: "ready", pinger: stubPinger{}, wantCode: http.StatusOK, wantStatus: "ready"},
		{name: "ping error", pinger: stubPinger{err: errors.New("connection refused")}, wantCode: http.StatusServiceUnavailable, wantStatus: "not_ready"},
		{name: "nil pinger", pinger: nil, wantCode: http.StatusServiceUnavailable, wantStatus: "not_ready"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(tc.pinger)
			req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
			rec := httptest.NewRecorder()

			srv.Handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("GET /readyz status = %d, want %d", rec.Code, tc.wantCode)
			}
			var body map[string]string
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body["status"] != tc.wantStatus {
				t.Fatalf("body status = %q, want %q", body["status"], tc.wantStatus)
			}
		})
	}
}

func TestRequestIDMiddleware(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		wantID string
	}{
		{name: "valid correlation id", input: "req-123_abc.456:789", wantID: "req-123_abc.456:789"},
		{name: "empty header", input: "", wantID: ""},
		{name: "too long", input: strings.Repeat("a", 129), wantID: ""},
		{name: "max length", input: strings.Repeat("a", 128), wantID: strings.Repeat("a", 128)},
		{name: "rejects spaces and punctuation", input: "bad id; drop", wantID: ""},
		{name: "rejects non-ascii", input: "req-é", wantID: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(stubPinger{})
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			if tc.input != "" {
				req.Header.Set("X-Request-ID", tc.input)
			}
			rec := httptest.NewRecorder()

			srv.Handler.ServeHTTP(rec, req)

			if got := rec.Header().Get("X-Request-ID"); got != tc.wantID {
				t.Fatalf("X-Request-ID = %q, want %q", got, tc.wantID)
			}
		})
	}
}

func TestMetricsEndpointEnabled(t *testing.T) {
	reg := metrics.NewRegistry()
	srv := NewServerWithOptions(stubPinger{}, Options{MetricsEnabled: true, Metrics: reg})

	// Trigger /healthz (200), /readyz with failing pinger would be 503 (covered below),
	// and an unmatched raw path with a forbidden ID + request ID header.
	hReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	hReq.Header.Set("X-Request-ID", "req-sensitive-id-123")
	hRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", hRec.Code)
	}

	rawPath := "/api/v1/organizations/org-secret-999/events/evt-secret-888"
	uReq := httptest.NewRequest(http.MethodGet, rawPath, nil)
	uRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(uRec, uReq)
	if uRec.Code != http.StatusNotFound {
		t.Fatalf("GET unmatched status = %d, want 404", uRec.Code)
	}

	// Scrape /metrics twice to confirm scrapes are not counted as HTTP traffic.
	var body string
	for i := 0; i < 2; i++ {
		mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		mRec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", mRec.Code)
		}
		if got := mRec.Header().Get("Content-Type"); got != metrics.ContentType {
			t.Fatalf("Content-Type = %q, want %q", got, metrics.ContentType)
		}
		body = mRec.Body.String()
	}

	want := []string{
		`accordrail_http_requests_total{method="GET",route="/healthz",status_class="2xx"} 1`,
		`accordrail_http_request_duration_seconds_count{method="GET",route="/healthz",status_class="2xx"} 1`,
		`accordrail_http_requests_total{method="GET",route="unmatched",status_class="4xx"} 1`,
	}
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("metrics output missing %q\nGot:\n%s", s, body)
		}
	}

	// Scrapes must not appear in request counters.
	if strings.Contains(body, `route="/metrics"`) {
		t.Fatalf("metrics output should exclude /metrics scrape requests:\n%s", body)
	}
	// Forbidden identifiers and raw paths must never appear as labels.
	for _, forbidden := range []string{rawPath, "org-secret-999", "evt-secret-888", "req-sensitive-id-123"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("metrics output leaked forbidden value %q:\n%s", forbidden, body)
		}
	}
}

func TestMetricsEndpointRecordsReadyzStatusClass(t *testing.T) {
	reg := metrics.NewRegistry()
	srv := NewServerWithOptions(stubPinger{err: errors.New("db down")}, Options{MetricsEnabled: true, Metrics: reg})

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz status = %d, want 503", rec.Code)
	}

	out := reg.Expose()
	if !strings.Contains(out, `accordrail_http_requests_total{method="GET",route="/readyz",status_class="5xx"} 1`) {
		t.Fatalf("expected 5xx status_class for failed /readyz:\n%s", out)
	}
	if strings.Contains(out, "db down") {
		t.Fatalf("error message leaked into metrics output:\n%s", out)
	}
}

func TestMetricsEndpointDisabled(t *testing.T) {
	reg := metrics.NewRegistry()
	srv := NewServerWithOptions(stubPinger{}, Options{MetricsEnabled: false, Metrics: reg})

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics when disabled status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "accordrail_http_requests_total") {
		t.Fatalf("GET /metrics when disabled leaked metrics body: %s", rec.Body.String())
	}
	if reg.Expose() == "" {
		t.Fatal("expected registry Expose() to still work independently")
	}
	if strings.Contains(reg.Expose(), `accordrail_http_requests_total{`) {
		t.Fatalf("expected no HTTP requests recorded when metrics disabled:\n%s", reg.Expose())
	}
}

func TestMetricsHeadAndMethodNotAllowed(t *testing.T) {
	reg := metrics.NewRegistry()
	srv := NewServerWithOptions(stubPinger{}, Options{MetricsEnabled: true, Metrics: reg})

	// HEAD /healthz returns 200 with empty body and is recorded.
	headHealthReq := httptest.NewRequest(http.MethodHead, "/healthz", nil)
	headHealthRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(headHealthRec, headHealthReq)
	if headHealthRec.Code != http.StatusOK {
		t.Fatalf("HEAD /healthz status = %d, want 200", headHealthRec.Code)
	}

	// HEAD /metrics returns 200 with empty body and is excluded from HTTP metrics.
	headMetricsReq := httptest.NewRequest(http.MethodHead, "/metrics", nil)
	headMetricsRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(headMetricsRec, headMetricsReq)
	if headMetricsRec.Code != http.StatusOK {
		t.Fatalf("HEAD /metrics status = %d, want 200", headMetricsRec.Code)
	}
	if got := headMetricsRec.Header().Get("Content-Type"); got != metrics.ContentType {
		t.Fatalf("HEAD /metrics Content-Type = %q, want %q", got, metrics.ContentType)
	}
	if headMetricsRec.Body.Len() != 0 {
		t.Fatalf("HEAD /metrics body length = %d, want 0", headMetricsRec.Body.Len())
	}

	// POST /metrics returns 405 and IS counted as an HTTP request.
	postMetricsReq := httptest.NewRequest(http.MethodPost, "/metrics", nil)
	postMetricsRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(postMetricsRec, postMetricsReq)
	if postMetricsRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics status = %d, want 405", postMetricsRec.Code)
	}

	out := reg.Expose()
	want := []string{
		`accordrail_http_requests_total{method="HEAD",route="/healthz",status_class="2xx"} 1`,
		`accordrail_http_requests_total{method="POST",route="unmatched",status_class="4xx"} 1`,
	}
	for _, s := range want {
		if !strings.Contains(out, s) {
			t.Errorf("metrics output missing %q\nGot:\n%s", s, out)
		}
	}
	if strings.Contains(out, `route="/metrics"`) {
		t.Fatalf("HEAD /metrics scrape should be excluded from HTTP metrics:\n%s", out)
	}
}

func TestStatusRecorderUnwrapAndFirstWriteHeader(t *testing.T) {
	base := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: base, status: http.StatusOK}

	if sr.Unwrap() != base {
		t.Fatal("Unwrap() did not return underlying ResponseWriter")
	}

	sr.WriteHeader(http.StatusCreated)
	sr.WriteHeader(http.StatusInternalServerError)
	if sr.status != http.StatusCreated {
		t.Fatalf("recorded status = %d, want first status %d", sr.status, http.StatusCreated)
	}

	// Implicit 200 OK when Write is called before WriteHeader.
	base2 := httptest.NewRecorder()
	sr2 := &statusRecorder{ResponseWriter: base2, status: http.StatusOK}
	if _, err := sr2.Write([]byte("ok")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	sr2.WriteHeader(http.StatusBadRequest)
	if sr2.status != http.StatusOK {
		t.Fatalf("recorded status after implicit Write = %d, want %d", sr2.status, http.StatusOK)
	}
}

func assertSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
		"Cache-Control":           "no-store",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Fatalf("header %s = %q, want %q", k, got, v)
		}
	}
}

func decodeErrorBody(t *testing.T, rec *httptest.ResponseRecorder) ErrorResponse {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json prefix", ct)
	}
	var resp ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode error envelope: %v (body=%q)", err, rec.Body.String())
	}
	return resp
}

func TestSecurityHeadersOnAllResponses(t *testing.T) {
	var logBuf bytes.Buffer
	logger := logging.NewWithWriter(&logBuf, "error")
	srv := newServer(stubPinger{}, logger)

	cases := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{name: "healthz 200", method: http.MethodGet, path: "/healthz", want: http.StatusOK},
		{name: "readyz 200", method: http.MethodGet, path: "/readyz", want: http.StatusOK},
		{name: "not found 404", method: http.MethodGet, path: "/missing", want: http.StatusNotFound},
		{name: "method not allowed 405", method: http.MethodPost, path: "/healthz", want: http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
			}
			assertSecurityHeaders(t, rec.Header())
		})
	}
}

func TestNotFoundAndMethodNotAllowedJSON(t *testing.T) {
	srv := NewServer(stubPinger{})

	t.Run("404 JSON", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
		req.Header.Set("X-Request-ID", "req-404-abc")
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		resp := decodeErrorBody(t, rec)
		if resp.Error.Code != "not_found" || resp.Error.Message == "" || resp.Error.RequestID != "req-404-abc" {
			t.Fatalf("error body = %+v, want not_found with request_id req-404-abc", resp)
		}
	})

	t.Run("404 omits request_id when absent or invalid", func(t *testing.T) {
		for _, id := range []string{"", "bad id; drop"} {
			req := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
			if id != "" {
				req.Header.Set("X-Request-ID", id)
			}
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			var raw map[string]map[string]any
			if err := json.NewDecoder(rec.Body).Decode(&raw); err != nil {
				t.Fatalf("decode raw error body: %v", err)
			}
			if _, exists := raw["error"]["request_id"]; exists {
				t.Fatalf("expected request_id omitted for input %q, got %v", id, raw["error"]["request_id"])
			}
		}
	})

	t.Run("405 JSON preserves Allow", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/healthz", nil)
		req.Header.Set("X-Request-ID", "req-405-xyz")
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Fatalf("Allow header = %q, want to include GET", allow)
		}
		resp := decodeErrorBody(t, rec)
		if resp.Error.Code != "method_not_allowed" || resp.Error.Message == "" || resp.Error.RequestID != "req-405-xyz" {
			t.Fatalf("error body = %+v, want method_not_allowed with request_id req-405-xyz", resp)
		}
	})

	t.Run("handler JSON 404 passes through", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /custom", func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, r, http.StatusNotFound, "agreement_not_found", "agreement does not exist")
		})
		handler := securityHeaders(interceptMuxErrors(mux))

		req := httptest.NewRequest(http.MethodGet, "/custom", nil)
		req.Header.Set("X-Request-ID", "req-custom-1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		resp := decodeErrorBody(t, rec)
		if resp.Error.Code != "agreement_not_found" || resp.Error.Message != "agreement does not exist" || resp.Error.RequestID != "req-custom-1" {
			t.Fatalf("error body = %+v, want custom handler JSON with request_id", resp)
		}
	})
}

func TestRecoverPanic(t *testing.T) {
	t.Run("recovers panic, redacts log, returns safe 500", func(t *testing.T) {
		var buf bytes.Buffer
		logger := logging.NewWithWriter(&buf, "error")
		h := securityHeaders(recoverPanic(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("boom postgres://user:topsecret@db:5432/app")
		})))

		req := httptest.NewRequest(http.MethodGet, "/boom", nil)
		req.Header.Set("X-Request-ID", "req-panic-500")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if strings.Contains(rec.Body.String(), "topsecret") || strings.Contains(rec.Body.String(), "boom") {
			t.Fatalf("response leaked panic details: %s", rec.Body.String())
		}
		resp := decodeErrorBody(t, rec)
		if resp.Error.Code != "internal_error" || resp.Error.RequestID != "req-panic-500" {
			t.Fatalf("error body = %+v, want internal_error with request_id req-panic-500", resp)
		}
		logged := buf.String()
		if strings.Contains(logged, "topsecret") || !strings.Contains(logged, logging.Redacted) {
			t.Fatalf("panic log not redacted properly: %s", logged)
		}
	})

	t.Run("re-panics http.ErrAbortHandler", func(t *testing.T) {
		var buf bytes.Buffer
		logger := logging.NewWithWriter(&buf, "error")
		h := recoverPanic(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))

		defer func() {
			if rec := recover(); rec != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler", rec)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort", nil))
	})

	t.Run("does not overwrite already-written response", func(t *testing.T) {
		var buf bytes.Buffer
		logger := logging.NewWithWriter(&buf, "error")
		h := recoverPanic(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			panic("late panic")
		}))

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/late", nil))
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (must not overwrite written status)", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("body = %q, want empty", rec.Body.String())
		}
	})
}

func TestDecodeJSON(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}

	tests := []struct {
		name        string
		contentType string
		body        string
		maxBytes    int64
		wantStatus  int
		wantCode    string
	}{
		{name: "valid", contentType: "application/json; charset=utf-8", body: `{"name":"ok"}`, wantStatus: 0},
		{name: "missing content-type", contentType: "", body: `{"name":"ok"}`, wantStatus: http.StatusUnsupportedMediaType, wantCode: "unsupported_media_type"},
		{name: "text/plain", contentType: "text/plain", body: `{"name":"ok"}`, wantStatus: http.StatusUnsupportedMediaType, wantCode: "unsupported_media_type"},
		{name: "empty body", contentType: "application/json", body: ``, wantStatus: http.StatusBadRequest, wantCode: "invalid_json"},
		{name: "malformed json", contentType: "application/json", body: `{bad`, wantStatus: http.StatusBadRequest, wantCode: "invalid_json"},
		{name: "unknown field", contentType: "application/json", body: `{"name":"ok","internal_secret":1}`, wantStatus: http.StatusBadRequest, wantCode: "invalid_json"},
		{name: "trailing token", contentType: "application/json", body: `{"name":"a"}{"name":"b"}`, wantStatus: http.StatusBadRequest, wantCode: "invalid_json"},
		{name: "too large", contentType: "application/json", body: `{"name":"` + strings.Repeat("x", 64) + `"}`, maxBytes: 32, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "payload_too_large"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/decode", strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			var dst payload
			err := DecodeJSON(rec, req, &dst, tc.maxBytes)

			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("DecodeJSON() error = %v, want nil", err)
				}
				if dst.Name != "ok" {
					t.Fatalf("dst.Name = %q, want ok", dst.Name)
				}
				return
			}
			var reqErr *RequestError
			if !errors.As(err, &reqErr) {
				t.Fatalf("DecodeJSON() error = %v, want *RequestError", err)
			}
			if reqErr.Status != tc.wantStatus || reqErr.Code != tc.wantCode {
				t.Fatalf("RequestError = %+v, want status=%d code=%q", reqErr, tc.wantStatus, tc.wantCode)
			}
			if strings.Contains(reqErr.Message, "internal_secret") || strings.Contains(reqErr.Message, "payload") {
				t.Fatalf("RequestError leaked internal detail: %q", reqErr.Message)
			}
		})
	}
}
func TestTraceMiddlewarePropagationAndInvalidHeaders(t *testing.T) {
	const (
		traceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
		spanID      = "00f067aa0ba902b7"
		traceparent = "00-" + traceID + "-" + spanID + "-01"
		tracestate  = "vendor=value123"
	)

	t.Run("valid traceparent and tracestate", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		srv := NewServerWithTracing(stubPinger{}, tp, nil)
		req := httptest.NewRequest(http.MethodGet, "/healthz?token=secret-query", nil)
		req.Header.Set("traceparent", traceparent)
		req.Header.Set("tracestate", tracestate)
		req.Header.Set("X-Request-ID", "req-trace-1")
		req.Header.Set("X-Organization-ID", "org-secret-uuid")
		rec := httptest.NewRecorder()

		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.Header().Get("X-Request-ID") != "req-trace-1" {
			t.Fatalf("X-Request-ID not preserved: %q", rec.Header().Get("X-Request-ID"))
		}

		spans := exp.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		sp := spans[0]
		if sp.SpanContext.TraceID().String() != traceID {
			t.Fatalf("traceID = %s, want %s", sp.SpanContext.TraceID(), traceID)
		}
		if sp.Parent.SpanID().String() != spanID {
			t.Fatalf("parent spanID = %s, want %s", sp.Parent.SpanID(), spanID)
		}
		if sp.SpanContext.TraceState().String() != tracestate {
			t.Fatalf("tracestate = %q, want %q", sp.SpanContext.TraceState().String(), tracestate)
		}
		if sp.Name != "GET /healthz" {
			t.Fatalf("span name = %q, want GET /healthz", sp.Name)
		}

		attrs := map[string]string{}
		for _, kv := range sp.Attributes {
			attrs[string(kv.Key)] = kv.Value.Emit()
			if strings.Contains(kv.Value.Emit(), "secret-query") || strings.Contains(kv.Value.Emit(), "org-secret-uuid") || strings.Contains(kv.Value.Emit(), "req-trace-1") {
				t.Fatalf("sensitive or high-cardinality value leaked in span attribute %s=%s", kv.Key, kv.Value.Emit())
			}
		}
		if attrs["http.route"] != "/healthz" {
			t.Fatalf("http.route = %q, want /healthz", attrs["http.route"])
		}
	})

	t.Run("missing header creates local root span", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		srv := NewServerWithTracing(stubPinger{}, tp, nil)
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		spans := exp.GetSpans()
		if len(spans) != 1 || spans[0].Parent.IsValid() || !spans[0].SpanContext.TraceID().IsValid() {
			t.Fatalf("expected 1 local root span, got %#v", spans)
		}
	})

	t.Run("invalid traceparent ignored without 400 or logging raw value", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))

		srv := NewServerWithTracing(stubPinger{}, tp, logger)
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("traceparent", "malformed-bearer-secret-token")
		rec := httptest.NewRecorder()

		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d (must not return 400)", rec.Code, http.StatusOK)
		}
		if strings.Contains(logs.String(), "malformed-bearer-secret-token") {
			t.Fatalf("raw invalid traceparent leaked into logs: %s", logs.String())
		}
		if !strings.Contains(logs.String(), `"invalid_traceparent":true`) {
			t.Fatalf("expected invalid_traceparent flag in log, got %s", logs.String())
		}
		spans := exp.GetSpans()
		if len(spans) != 1 || spans[0].Parent.IsValid() {
			t.Fatalf("expected local root span after invalid header, got %#v", spans)
		}
	})

	t.Run("invalid tracestate dropped while keeping valid traceparent", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		srv := NewServerWithTracing(stubPinger{}, tp, nil)
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("traceparent", traceparent)
		req.Header.Set("tracestate", "INVALID KEY=secret")
		rec := httptest.NewRecorder()

		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		spans := exp.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].SpanContext.TraceID().String() != traceID {
			t.Fatalf("traceID = %s, want %s", spans[0].SpanContext.TraceID(), traceID)
		}
		if spans[0].SpanContext.TraceState().Len() != 0 {
			t.Fatalf("expected invalid tracestate dropped, got %q", spans[0].SpanContext.TraceState().String())
		}
	})

	t.Run("5xx sets safe error status without leaking details", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		srv := NewServerWithTracing(stubPinger{err: errors.New("db password=secret")}, tp, nil)
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
		}
		spans := exp.GetSpans()
		if len(spans) != 1 || spans[0].Status.Code != codes.Error || spans[0].Status.Description != "http_server_error" {
			t.Fatalf("unexpected span status: %+v", spans[0].Status)
		}
	})

	t.Run("unmatched path omits unbounded route attribute", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		srv := NewServerWithTracing(stubPinger{}, tp, nil)
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nonexistent/org-12345", nil))

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
		}
		spans := exp.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		for _, kv := range spans[0].Attributes {
			if kv.Key == "http.route" || strings.Contains(kv.Value.Emit(), "org-12345") {
				t.Fatalf("unbounded path leaked in span attribute %s=%s", kv.Key, kv.Value.Emit())
			}
		}
	})

	t.Run("disabled noop tracer preserves behavior", func(t *testing.T) {
		srv := NewServerWithTracing(stubPinger{}, noop.NewTracerProvider(), nil)
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Header.Set("traceparent", traceparent)
		rec := httptest.NewRecorder()

		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
	})
}
