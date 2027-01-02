package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

const (
	validTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
	validSpanID      = "00f067aa0ba902b7"
	validTraceparent = "00-" + validTraceID + "-" + validSpanID + "-01"
	validTracestate  = "rojo=00f067aa0ba902b7,congo=t61rcWkgMzE"
)

func TestValidateTraceparent(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{name: "valid sampled", raw: validTraceparent, want: validTraceparent, ok: true},
		{name: "valid with whitespace", raw: "  " + validTraceparent + "  ", want: validTraceparent, ok: true},
		{name: "valid unsampled", raw: "00-" + validTraceID + "-" + validSpanID + "-00", want: "00-" + validTraceID + "-" + validSpanID + "-00", ok: true},
		{name: "empty", raw: "", ok: false},
		{name: "wrong version", raw: "01-" + validTraceID + "-" + validSpanID + "-01", ok: false},
		{name: "uppercase hex rejected", raw: "00-4BF92F3577B34DA6A3CE929D0E0E4736-" + validSpanID + "-01", ok: false},
		{name: "all-zero trace id", raw: "00-00000000000000000000000000000000-" + validSpanID + "-01", ok: false},
		{name: "all-zero span id", raw: "00-" + validTraceID + "-0000000000000000-01", ok: false},
		{name: "too short", raw: "00-1234-5678-01", ok: false},
		{name: "extra suffix", raw: validTraceparent + "-extra", ok: false},
		{name: "bad delimiter", raw: "00_" + validTraceID + "-" + validSpanID + "-01", ok: false},
		{name: "non-hex chars", raw: "00-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz-" + validSpanID + "-01", ok: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ValidateTraceparent(tc.raw)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ValidateTraceparent(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestValidateTracestate(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{name: "empty is valid", raw: "", want: "", ok: true},
		{name: "valid list", raw: validTracestate, want: validTracestate, ok: true},
		{name: "oversized rejected", raw: "k=" + strings.Repeat("a", MaxTracestateLen), ok: false},
		{name: "control char rejected", raw: "k=val\nue", ok: false},
		{name: "invalid key rejected", raw: "INVALID=val", ok: false},
		{name: "missing equals rejected", raw: "novalue", ok: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ValidateTracestate(tc.raw)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ValidateTracestate(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestExtractHTTP(t *testing.T) {
	t.Run("valid traceparent and tracestate", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderTraceparent, validTraceparent)
		h.Set(HeaderTracestate, validTracestate)

		ctx, res := ExtractHTTP(context.Background(), h)
		if !res.HasRemoteContext || res.InvalidTraceparent || res.InvalidTracestate {
			t.Fatalf("unexpected ExtractResult: %+v", res)
		}
		sc := trace.SpanContextFromContext(ctx)
		if sc.TraceID().String() != validTraceID || sc.SpanID().String() != validSpanID {
			t.Fatalf("extracted SpanContext = %s/%s, want %s/%s", sc.TraceID(), sc.SpanID(), validTraceID, validSpanID)
		}
		if sc.TraceState().String() != validTracestate {
			t.Fatalf("extracted tracestate = %q, want %q", sc.TraceState().String(), validTracestate)
		}
	})

	t.Run("missing headers", func(t *testing.T) {
		ctx, res := ExtractHTTP(context.Background(), http.Header{})
		if res.HasRemoteContext || res.InvalidTraceparent || res.InvalidTracestate {
			t.Fatalf("unexpected ExtractResult: %+v", res)
		}
		if trace.SpanContextFromContext(ctx).IsValid() {
			t.Fatal("expected invalid SpanContext for missing headers")
		}
	})

	t.Run("duplicate traceparent rejected safely", func(t *testing.T) {
		h := http.Header{}
		h.Add(HeaderTraceparent, validTraceparent)
		h.Add(HeaderTraceparent, validTraceparent)
		h.Set(HeaderTracestate, validTracestate)

		ctx, res := ExtractHTTP(context.Background(), h)
		if res.HasRemoteContext || !res.InvalidTraceparent {
			t.Fatalf("unexpected ExtractResult for duplicate traceparent: %+v", res)
		}
		if trace.SpanContextFromContext(ctx).IsValid() {
			t.Fatal("expected invalid SpanContext for duplicate traceparent")
		}
	})

	t.Run("invalid tracestate dropped while preserving valid traceparent", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderTraceparent, validTraceparent)
		h.Set(HeaderTracestate, "BADKEY=value")

		ctx, res := ExtractHTTP(context.Background(), h)
		if !res.HasRemoteContext || res.InvalidTraceparent || !res.InvalidTracestate {
			t.Fatalf("unexpected ExtractResult: %+v", res)
		}
		sc := trace.SpanContextFromContext(ctx)
		if sc.TraceID().String() != validTraceID {
			t.Fatalf("expected traceID %s preserved, got %s", validTraceID, sc.TraceID())
		}
		if sc.TraceState().Len() != 0 {
			t.Fatalf("expected invalid tracestate dropped, got %q", sc.TraceState().String())
		}
	})

	t.Run("tracestate without traceparent ignored", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderTracestate, validTracestate)

		ctx, res := ExtractHTTP(context.Background(), h)
		if res.HasRemoteContext || !res.InvalidTracestate {
			t.Fatalf("unexpected ExtractResult: %+v", res)
		}
		if trace.SpanContextFromContext(ctx).IsValid() {
			t.Fatal("expected no SpanContext when traceparent is absent")
		}
	})

	t.Run("oversized tracestate dropped", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderTraceparent, validTraceparent)
		h.Set(HeaderTracestate, "k="+strings.Repeat("x", MaxTracestateLen+10))

		ctx, res := ExtractHTTP(context.Background(), h)
		if !res.HasRemoteContext || !res.InvalidTracestate {
			t.Fatalf("unexpected ExtractResult: %+v", res)
		}
		if sc := trace.SpanContextFromContext(ctx); sc.TraceState().Len() != 0 {
			t.Fatalf("expected oversized tracestate dropped, got %q", sc.TraceState().String())
		}
	})
}

func TestFromContextAndContextWithTraceContext(t *testing.T) {
	if tc := FromContext(context.Background()); !tc.IsEmpty() {
		t.Fatalf("FromContext(empty) = %+v, want empty", tc)
	}

	origCtx, res := ContextWithTraceContext(context.Background(), TraceContext{
		Traceparent: validTraceparent,
		Tracestate:  validTracestate,
	})
	if !res.HasRemoteContext || res.InvalidTraceparent || res.InvalidTracestate {
		t.Fatalf("unexpected ExtractResult: %+v", res)
	}

	tc := FromContext(origCtx)
	if tc.Traceparent != validTraceparent || tc.Tracestate != validTracestate {
		t.Fatalf("FromContext() = %+v, want traceparent=%q tracestate=%q", tc, validTraceparent, validTracestate)
	}

	// Restoring invalid persisted trace context returns unchanged context.
	invalidCtx, res := ContextWithTraceContext(context.Background(), TraceContext{
		Traceparent: "not-a-traceparent",
		Tracestate:  validTracestate,
	})
	if res.HasRemoteContext || !res.InvalidTraceparent {
		t.Fatalf("unexpected ExtractResult for invalid persisted context: %+v", res)
	}
	if trace.SpanContextFromContext(invalidCtx).IsValid() {
		t.Fatal("expected invalid SpanContext")
	}
}

func TestNewHTTPTransportInjectsHeadersWithoutMutatingRequest(t *testing.T) {
	ctx, _ := ContextWithTraceContext(context.Background(), TraceContext{
		Traceparent: validTraceparent,
		Tracestate:  validTracestate,
	})

	var captured http.Header
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		captured = req.Header.Clone()
		rec := httptest.NewRecorder()
		return rec.Result(), nil
	})

	client := &http.Client{Transport: NewHTTPTransport(base)}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/resource", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_ = resp.Body.Close()

	if captured.Get(HeaderTraceparent) != validTraceparent {
		t.Fatalf("outbound traceparent = %q, want %q", captured.Get(HeaderTraceparent), validTraceparent)
	}
	if captured.Get(HeaderTracestate) != validTracestate {
		t.Fatalf("outbound tracestate = %q, want %q", captured.Get(HeaderTracestate), validTracestate)
	}
	if req.Header.Get(HeaderTraceparent) != "" {
		t.Fatalf("original request header was mutated: %q", req.Header.Get(HeaderTraceparent))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
