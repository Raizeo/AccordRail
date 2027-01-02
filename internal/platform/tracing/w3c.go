package tracing

import (
	"context"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	// HeaderTraceparent is the W3C Trace Context traceparent header name.
	HeaderTraceparent = "traceparent"
	// HeaderTracestate is the W3C Trace Context tracestate header name.
	HeaderTracestate = "tracestate"

	// TraceparentLen is the exact length of a W3C Trace Context version 00 traceparent value.
	TraceparentLen = 55
	// MaxTracestateLen is the maximum accepted length for a W3C tracestate header value.
	MaxTracestateLen = 512

	zeroTraceID = "00000000000000000000000000000000"
	zeroSpanID  = "0000000000000000"
)

var w3cPropagator = propagation.TraceContext{}

// TraceContext holds validated, minimal W3C Trace Context fields suitable for
// persistence alongside asynchronous work items such as outbox events.
type TraceContext struct {
	Traceparent string
	Tracestate  string
}

// IsEmpty reports whether no valid traceparent value is present.
func (tc TraceContext) IsEmpty() bool {
	return tc.Traceparent == ""
}

// ExtractResult reports the outcome of validating incoming W3C Trace Context headers.
type ExtractResult struct {
	// HasRemoteContext is true when a valid traceparent was extracted.
	HasRemoteContext bool
	// InvalidTraceparent is true when a traceparent header was present but malformed or duplicated.
	InvalidTraceparent bool
	// InvalidTracestate is true when a tracestate header was present but malformed, oversized, or rejected.
	InvalidTracestate bool
}

// ValidateTraceparent validates a W3C Trace Context version 00 traceparent string.
// It accepts optional surrounding ASCII whitespace and returns the trimmed value.
func ValidateTraceparent(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if len(v) != TraceparentLen {
		return "", false
	}
	if v[0] != '0' || v[1] != '0' || v[2] != '-' || v[35] != '-' || v[52] != '-' {
		return "", false
	}
	if !isLowerHex(v[3:35]) || !isLowerHex(v[36:52]) || !isLowerHex(v[53:55]) {
		return "", false
	}
	if v[3:35] == zeroTraceID || v[36:52] == zeroSpanID {
		return "", false
	}
	carrier := propagation.MapCarrier{HeaderTraceparent: v}
	sc := trace.SpanContextFromContext(w3cPropagator.Extract(context.Background(), carrier))
	if !sc.IsValid() {
		return "", false
	}
	return v, true
}

// ValidateTracestate validates a W3C Trace Context tracestate string.
// An empty string is treated as absent and valid. Values exceeding MaxTracestateLen,
// containing control characters, or failing W3C grammar validation are rejected.
func ValidateTracestate(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", true
	}
	if len(v) > MaxTracestateLen || hasControlChar(v) {
		return "", false
	}
	if _, err := trace.ParseTraceState(v); err != nil {
		return "", false
	}
	return v, true
}

// SanitizeTraceContext validates raw traceparent and tracestate values.
// If traceparent is missing or invalid, both fields are cleared.
// If tracestate is invalid while traceparent is valid, only tracestate is dropped
// in accordance with the W3C Trace Context specification.
func SanitizeTraceContext(rawTraceparent, rawTracestate string) (TraceContext, ExtractResult) {
	var res ExtractResult

	tpTrimmed := strings.TrimSpace(rawTraceparent)
	tsTrimmed := strings.TrimSpace(rawTracestate)

	if tpTrimmed == "" {
		if tsTrimmed != "" {
			res.InvalidTracestate = true
		}
		return TraceContext{}, res
	}

	tp, ok := ValidateTraceparent(tpTrimmed)
	if !ok {
		res.InvalidTraceparent = true
		return TraceContext{}, res
	}

	res.HasRemoteContext = true
	if tsTrimmed == "" {
		return TraceContext{Traceparent: tp}, res
	}

	ts, ok := ValidateTracestate(tsTrimmed)
	if !ok {
		res.InvalidTracestate = true
		return TraceContext{Traceparent: tp}, res
	}

	return TraceContext{Traceparent: tp, Tracestate: ts}, res
}

// ExtractHTTP safely extracts W3C Trace Context headers from an incoming HTTP request.
// Malformed, oversized, or duplicate traceparent headers are ignored without error.
// Invalid tracestate values are dropped while preserving a valid traceparent.
func ExtractHTTP(ctx context.Context, header http.Header) (context.Context, ExtractResult) {
	if header == nil {
		return ctx, ExtractResult{}
	}

	tpValues := header.Values(HeaderTraceparent)
	tsValues := header.Values(HeaderTracestate)

	if len(tpValues) == 0 {
		res := ExtractResult{}
		if len(tsValues) > 0 && hasNonEmpty(tsValues) {
			res.InvalidTracestate = true
		}
		return ctx, res
	}
	if len(tpValues) > 1 {
		// Multiple traceparent headers are ambiguous and forbidden by W3C Trace Context.
		return ctx, ExtractResult{InvalidTraceparent: true}
	}

	var rawTS string
	var tsInvalid bool
	if len(tsValues) > 0 {
		joined := strings.Join(tsValues, ",")
		rawTS = joined
		if len(strings.TrimSpace(joined)) > MaxTracestateLen {
			tsInvalid = true
			rawTS = ""
		}
	}

	tc, res := SanitizeTraceContext(tpValues[0], rawTS)
	if tsInvalid {
		res.InvalidTracestate = true
	}
	if tc.IsEmpty() {
		return ctx, res
	}

	return extractValidated(ctx, tc), res
}

// InjectHTTP writes W3C Trace Context headers for ctx onto header.
// It is a safe no-op when ctx carries no valid span context.
func InjectHTTP(ctx context.Context, header http.Header) {
	if header == nil {
		return
	}
	w3cPropagator.Inject(ctx, propagation.HeaderCarrier(header))
}

// FromContext extracts validated W3C Trace Context fields from the active span in ctx.
// It returns an empty TraceContext when ctx contains no valid span context.
func FromContext(ctx context.Context) TraceContext {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return TraceContext{}
	}
	carrier := propagation.MapCarrier{}
	w3cPropagator.Inject(ctx, carrier)
	tc, _ := SanitizeTraceContext(carrier.Get(HeaderTraceparent), carrier.Get(HeaderTracestate))
	return tc
}

// ContextWithTraceContext restores validated persisted W3C Trace Context fields into ctx.
// If the stored fields are empty or invalid, ctx is returned unchanged.
func ContextWithTraceContext(ctx context.Context, tc TraceContext) (context.Context, ExtractResult) {
	sanitized, res := SanitizeTraceContext(tc.Traceparent, tc.Tracestate)
	if sanitized.IsEmpty() {
		return ctx, res
	}
	return extractValidated(ctx, sanitized), res
}

func extractValidated(ctx context.Context, tc TraceContext) context.Context {
	carrier := propagation.MapCarrier{
		HeaderTraceparent: tc.Traceparent,
	}
	if tc.Tracestate != "" {
		carrier.Set(HeaderTracestate, tc.Tracestate)
	}
	return w3cPropagator.Extract(ctx, carrier)
}

// NewHTTPTransport wraps base so outbound HTTP requests carry W3C Trace Context headers.
// If base is nil, http.DefaultTransport is used.
func NewHTTPTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &injectingTransport{base: base}
}

type injectingTransport struct {
	base http.RoundTripper
}

func (t *injectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	InjectHTTP(clone.Context(), clone.Header)
	return t.base.RoundTrip(clone)
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isHexLower := c >= 'a' && c <= 'f'
		if !isDigit && !isHexLower {
			return false
		}
	}
	return true
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasNonEmpty(values []string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}
