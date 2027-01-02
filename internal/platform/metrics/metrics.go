package metrics

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// ContentType is the Prometheus text exposition format version 0.0.4 media type.
	ContentType = "text/plain; version=0.0.4; charset=utf-8"

	// Outbox processing outcome labels.
	OutcomeSucceeded  = "succeeded"
	OutcomeFailed     = "failed"
	OutcomeDeadLetter = "dead_letter"
	OutcomeLeaseLost  = "lease_lost"
	OutcomeStoreError = "store_error"

	// RouteUnmatched is used for HTTP requests that do not match a known route pattern.
	RouteUnmatched = "unmatched"
)

var (
	// defaultDurationBuckets are standard latency buckets in seconds for HTTP and outbox handlers.
	defaultDurationBuckets = [...]float64{
		0.005, 0.01, 0.025, 0.05, 0.1, 0.25,
		0.5, 1, 2.5, 5, 10,
	}

	allowedMethods = map[string]struct{}{
		http.MethodGet:     {},
		http.MethodHead:    {},
		http.MethodPost:    {},
		http.MethodPut:     {},
		http.MethodPatch:   {},
		http.MethodDelete:  {},
		http.MethodOptions: {},
	}

	allowedRoutes = map[string]struct{}{
		"/healthz":                         {},
		"/readyz":                          {},
		"/api/v1/agreements":               {},
		"/api/v1/agreements/{id}":          {},
		"/api/v1/reconciliation-runs":      {},
		"/api/v1/reconciliation-runs/{id}": {},
	}

	allowedOutcomes = map[string]struct{}{
		OutcomeSucceeded:  {},
		OutcomeFailed:     {},
		OutcomeDeadLetter: {},
		OutcomeLeaseLost:  {},
		OutcomeStoreError: {},
	}
)

type httpKey struct {
	method      string
	route       string
	statusClass string
}

type histogram struct {
	bounds []float64
	// counts holds per-bucket (non-cumulative) counts for len(bounds) finite buckets;
	// totalCount holds all observations (equivalent to the +Inf bucket).
	counts     []uint64
	totalCount uint64
	sum        float64
}

func newHistogram(bounds []float64) *histogram {
	cp := make([]float64, len(bounds))
	copy(cp, bounds)
	slices.Sort(cp)
	return &histogram{
		bounds: cp,
		counts: make([]uint64, len(cp)),
	}
}

func (h *histogram) observe(v float64) {
	if math.IsNaN(v) || v < 0 {
		return
	}
	h.totalCount++
	h.sum += v
	// Increment the first finite bucket with bound >= v; cumulative totals are
	// computed during exposition.
	for i, bound := range h.bounds {
		if v <= bound {
			h.counts[i]++
			break
		}
	}
}

type histogramSnapshot struct {
	bounds     []float64
	cumulative []uint64
	totalCount uint64
	sum        float64
}

func (h *histogram) snapshot() histogramSnapshot {
	cumulative := make([]uint64, len(h.bounds))
	var running uint64
	for i, c := range h.counts {
		running += c
		cumulative[i] = running
	}
	return histogramSnapshot{
		bounds:     h.bounds,
		cumulative: cumulative,
		totalCount: h.totalCount,
		sum:        h.sum,
	}
}

// Registry holds bounded-cardinality operational metrics for either the API or worker process.
// All methods are safe for concurrent use.
type Registry struct {
	mu sync.RWMutex

	httpRequests  map[httpKey]uint64
	httpDurations map[httpKey]*histogram

	outboxClaimed     atomic.Uint64
	outboxClaimErrors atomic.Uint64
	outboxInFlight    atomic.Int64
	outboxProcessed   map[string]uint64
	outboxDurations   map[string]*histogram
}

// NewRegistry returns an initialized metrics Registry.
func NewRegistry() *Registry {
	return &Registry{
		httpRequests:    make(map[httpKey]uint64),
		httpDurations:   make(map[httpKey]*histogram),
		outboxProcessed: make(map[string]uint64),
		outboxDurations: make(map[string]*histogram),
	}
}

// RecordHTTPRequest records one completed HTTP request with bounded labels.
func (r *Registry) RecordHTTPRequest(method, route string, statusCode int, duration time.Duration) {
	if r == nil {
		return
	}
	key := httpKey{
		method:      normalizeMethod(method),
		route:       normalizeRoute(route),
		statusClass: normalizeStatusClass(statusCode),
	}
	secs := duration.Seconds()
	if secs < 0 {
		secs = 0
	}

	r.mu.Lock()
	r.httpRequests[key]++
	h, ok := r.httpDurations[key]
	if !ok {
		h = newHistogram(defaultDurationBuckets[:])
		r.httpDurations[key] = h
	}
	h.observe(secs)
	r.mu.Unlock()
}

// AddOutboxClaimed records events returned by a successful ClaimBatch call.
func (r *Registry) AddOutboxClaimed(n int) {
	if r == nil || n <= 0 {
		return
	}
	r.outboxClaimed.Add(uint64(n))
}

// IncOutboxClaimErrors records a failed ClaimBatch call (excluding context cancellation).
func (r *Registry) IncOutboxClaimErrors() {
	if r == nil {
		return
	}
	r.outboxClaimErrors.Add(1)
}

// IncOutboxInFlight increments the gauge of currently executing outbox events.
func (r *Registry) IncOutboxInFlight() {
	if r == nil {
		return
	}
	r.outboxInFlight.Add(1)
}

// DecOutboxInFlight decrements the gauge of currently executing outbox events.
func (r *Registry) DecOutboxInFlight() {
	if r == nil {
		return
	}
	r.outboxInFlight.Add(-1)
}

// RecordOutboxOutcome records the final persisted outcome and processing duration
// for a single outbox event. Unknown outcomes are normalized to OutcomeStoreError.
func (r *Registry) RecordOutboxOutcome(outcome string, duration time.Duration) {
	if r == nil {
		return
	}
	norm := normalizeOutcome(outcome)
	secs := duration.Seconds()
	if secs < 0 {
		secs = 0
	}

	r.mu.Lock()
	r.outboxProcessed[norm]++
	h, ok := r.outboxDurations[norm]
	if !ok {
		h = newHistogram(defaultDurationBuckets[:])
		r.outboxDurations[norm] = h
	}
	h.observe(secs)
	r.mu.Unlock()
}

// Handler returns an http.Handler serving metrics in Prometheus 0.0.4 text format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body := r.Expose()
		w.Header().Set("Content-Type", ContentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = w.Write([]byte(body))
		}
	})
}

// NewServer constructs a minimal HTTP server exposing only GET /metrics.
// Used by background processes such as the outbox worker so their metrics
// can be scraped independently of the main API process.
func NewServer(addr string, registry *Registry) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", registry.Handler())
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Expose renders all recorded metrics in deterministic Prometheus 0.0.4 text format.
func (r *Registry) Expose() string {
	if r == nil {
		return ""
	}
	var b strings.Builder

	// Snapshot map-backed metrics under a read lock.
	r.mu.RLock()
	httpKeys := make([]httpKey, 0, len(r.httpRequests))
	for k := range r.httpRequests {
		httpKeys = append(httpKeys, k)
	}
	httpCounts := make(map[httpKey]uint64, len(r.httpRequests))
	httpDurs := make(map[httpKey]histogramSnapshot, len(r.httpDurations))
	for _, k := range httpKeys {
		httpCounts[k] = r.httpRequests[k]
		if h, ok := r.httpDurations[k]; ok {
			httpDurs[k] = h.snapshot()
		}
	}

	outcomes := make([]string, 0, len(r.outboxProcessed))
	for o := range r.outboxProcessed {
		outcomes = append(outcomes, o)
	}
	outboxCounts := make(map[string]uint64, len(r.outboxProcessed))
	outboxDurs := make(map[string]histogramSnapshot, len(r.outboxDurations))
	for _, o := range outcomes {
		outboxCounts[o] = r.outboxProcessed[o]
		if h, ok := r.outboxDurations[o]; ok {
			outboxDurs[o] = h.snapshot()
		}
	}
	r.mu.RUnlock()

	sort.Slice(httpKeys, func(i, j int) bool {
		if httpKeys[i].method != httpKeys[j].method {
			return httpKeys[i].method < httpKeys[j].method
		}
		if httpKeys[i].route != httpKeys[j].route {
			return httpKeys[i].route < httpKeys[j].route
		}
		return httpKeys[i].statusClass < httpKeys[j].statusClass
	})
	sort.Strings(outcomes)

	// HTTP request counter.
	b.WriteString("# HELP accordrail_http_requests_total Total number of HTTP requests handled (excluding /metrics scrapes).\n")
	b.WriteString("# TYPE accordrail_http_requests_total counter\n")
	for _, k := range httpKeys {
		fmt.Fprintf(&b, "accordrail_http_requests_total{method=%q,route=%q,status_class=%q} %d\n",
			k.method, k.route, k.statusClass, httpCounts[k])
	}

	// HTTP request duration histogram.
	b.WriteString("# HELP accordrail_http_request_duration_seconds HTTP request latency in seconds (excluding /metrics scrapes).\n")
	b.WriteString("# TYPE accordrail_http_request_duration_seconds histogram\n")
	for _, k := range httpKeys {
		snap, ok := httpDurs[k]
		if !ok {
			continue
		}
		labels := fmt.Sprintf("method=%q,route=%q,status_class=%q", k.method, k.route, k.statusClass)
		writeHistogram(&b, "accordrail_http_request_duration_seconds", labels, snap)
	}

	// Outbox counters and gauge (always emitted so scrapers see zero values before first event).
	b.WriteString("# HELP accordrail_outbox_events_claimed_total Total number of outbox events returned by successful ClaimBatch calls.\n")
	b.WriteString("# TYPE accordrail_outbox_events_claimed_total counter\n")
	fmt.Fprintf(&b, "accordrail_outbox_events_claimed_total %d\n", r.outboxClaimed.Load())

	b.WriteString("# HELP accordrail_outbox_claim_errors_total Total number of non-cancellation outbox ClaimBatch errors.\n")
	b.WriteString("# TYPE accordrail_outbox_claim_errors_total counter\n")
	fmt.Fprintf(&b, "accordrail_outbox_claim_errors_total %d\n", r.outboxClaimErrors.Load())

	b.WriteString("# HELP accordrail_outbox_events_in_flight Current number of outbox events actively being processed.\n")
	b.WriteString("# TYPE accordrail_outbox_events_in_flight gauge\n")
	fmt.Fprintf(&b, "accordrail_outbox_events_in_flight %d\n", r.outboxInFlight.Load())

	// Outbox processed outcome counter.
	b.WriteString("# HELP accordrail_outbox_events_processed_total Total number of outbox event processing outcomes.\n")
	b.WriteString("# TYPE accordrail_outbox_events_processed_total counter\n")
	for _, o := range outcomes {
		fmt.Fprintf(&b, "accordrail_outbox_events_processed_total{outcome=%q} %d\n", o, outboxCounts[o])
	}

	// Outbox processing duration histogram.
	b.WriteString("# HELP accordrail_outbox_event_processing_duration_seconds Outbox event processing duration in seconds including Ack/Fail persistence.\n")
	b.WriteString("# TYPE accordrail_outbox_event_processing_duration_seconds histogram\n")
	for _, o := range outcomes {
		snap, ok := outboxDurs[o]
		if !ok {
			continue
		}
		writeHistogram(&b, "accordrail_outbox_event_processing_duration_seconds", fmt.Sprintf("outcome=%q", o), snap)
	}

	return b.String()
}

func writeHistogram(b *strings.Builder, name, labels string, snap histogramSnapshot) {
	prefix := ""
	if labels != "" {
		prefix = labels + ","
	}
	for i, bound := range snap.bounds {
		fmt.Fprintf(b, "%s_bucket{%sle=%q} %d\n", name, prefix, formatFloat(bound), snap.cumulative[i])
	}
	fmt.Fprintf(b, "%s_bucket{%sle=\"+Inf\"} %d\n", name, prefix, snap.totalCount)
	fmt.Fprintf(b, "%s_sum{%s} %s\n", name, labels, formatFloat(snap.sum))
	fmt.Fprintf(b, "%s_count{%s} %d\n", name, labels, snap.totalCount)
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func normalizeMethod(method string) string {
	if _, ok := allowedMethods[method]; ok {
		return method
	}
	return "OTHER"
}

func normalizeRoute(route string) string {
	if _, ok := allowedRoutes[route]; ok {
		return route
	}
	return RouteUnmatched
}

func normalizeStatusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 300 && code < 400:
		return "3xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

func normalizeOutcome(outcome string) string {
	if _, ok := allowedOutcomes[outcome]; ok {
		return outcome
	}
	return OutcomeStoreError
}
