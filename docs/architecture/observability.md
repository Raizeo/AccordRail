# Observability strategy

The foundation uses structured JSON logs, API liveness/readiness endpoints, zero-dependency Prometheus `0.0.4` operational metrics for both the API and outbox worker processes, and optional OpenTelemetry-compatible **W3C Trace Context** (`traceparent` / `tracestate`) propagation across HTTP, the PostgreSQL transactional outbox, and worker execution. Readiness checks PostgreSQL connectivity; liveness only indicates that the process is serving. Health responses reveal no database details.

Logs should carry operation and correlation context but never credentials, raw evidence, full event payloads, or unnecessary commercial data. OpenTelemetry, Prometheus server deployment, and Grafana dashboards remain planned until operational requirements warrant them.

## Metrics architecture

- **Implementation:** `internal/platform/metrics` provides a thread-safe, standard-library-only Prometheus text exposition (`text/plain; version=0.0.4; charset=utf-8`) registry.
- **Process separation:** The API and outbox worker run as separate OS processes, so each exposes its own `GET /metrics` endpoint:
  - API metrics are served on `HTTP_ADDR` (default `:8080`), alongside `/healthz` and `/readyz`.
  - Worker metrics are served on `WORKER_METRICS_ADDR` (default `:9091`) by a dedicated listener that exposes only `GET /metrics`.
- **Self-scrape exclusion:** The API HTTP middleware skips recording requests to `/metrics` so Prometheus scrapes do not inflate application traffic metrics or produce recursive scrape statistics.
- **Health endpoints unchanged:** `/healthz` and `/readyz` response bodies, status codes, and headers are unchanged.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `METRICS_ENABLED` | `true` | Enables or disables metrics registration and `GET /metrics` endpoints on both API and worker. Accepts `true`, `false`, `1`, or `0` (case-insensitive). |
| `WORKER_METRICS_ADDR` | `:9091` | `host:port` bind address for the outbox worker's metrics HTTP listener. Only validated and started when `METRICS_ENABLED=true`. |

When `METRICS_ENABLED=false`:
- The API does not register `GET /metrics` (returns `404 Not Found`) and does not record HTTP metrics.
- The worker uses a no-op metrics recorder and does not start its HTTP metrics listener.

## Exposed metrics

### HTTP API metrics

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `accordrail_http_requests_total` | `counter` | `method`, `route`, `status_class` | Total HTTP requests handled by the API (excluding `/metrics` scrapes). |
| `accordrail_http_request_duration_seconds` | `histogram` | `method`, `route`, `status_class` | HTTP request latency in seconds (excluding `/metrics` scrapes). |

Allowed HTTP label values:
- `method`: `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE`, `OPTIONS`, `OTHER`
- `route`: `/healthz`, `/readyz`, `unmatched`
- `status_class`: `2xx`, `3xx`, `4xx`, `5xx`, `other`

### Outbox worker metrics

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `accordrail_outbox_events_claimed_total` | `counter` | *(none)* | Total events returned by successful `ClaimBatch` calls. |
| `accordrail_outbox_claim_errors_total` | `counter` | *(none)* | Total non-cancellation `ClaimBatch` errors. |
| `accordrail_outbox_events_in_flight` | `gauge` | *(none)* | Current number of outbox events actively executing in `processOne`. |
| `accordrail_outbox_events_processed_total` | `counter` | `outcome` | Mutually exclusive persisted processing outcomes. |
| `accordrail_outbox_event_processing_duration_seconds` | `histogram` | `outcome` | End-to-end `processOne` duration in seconds (handler execution plus `Ack`/`Fail` persistence). |

Allowed outbox `outcome` label values:
- `succeeded`: Handler returned `nil` and `Ack` succeeded.
- `failed`: Handler failed and `Fail` succeeded with status `failed` (retryable).
- `dead_letter`: Handler failed and `Fail` succeeded with status `dead_letter` (exhausted retries).
- `lease_lost`: `Ack` or `Fail` returned `ErrLeaseLost`. Never counted as `succeeded`, `failed`, or `dead_letter`.
- `store_error`: `Ack` or `Fail` failed with any other error (or an unexpected outcome value was normalized). Never counted as `succeeded`, `failed`, or `dead_letter`.

Histogram buckets (in seconds) for both HTTP and outbox latency histograms are:
`0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, +Inf` (emitted with cumulative `_bucket` values, `_sum`, and `_count`).

## Cardinality and security restrictions

All labels are normalized against fixed allowlists inside `internal/platform/metrics`. The following must **never** be used as metric labels:
- Organization IDs
- Event IDs or aggregate IDs
- Request IDs / correlation IDs
- Idempotency keys
- Raw request URLs or unmatched paths
- Error messages or database details
- Credentials, tokens, or business payloads

## Local scraping

With `METRICS_ENABLED=true` and both processes running locally:

```sh
# Scrape API metrics
curl http://localhost:8080/metrics

# Scrape worker metrics
curl http://localhost:9091/metrics
```

## Current limitations

- **Queue depth is not exposed.** The existing `outbox.Store` does not yet provide a queue-depth query, and running periodic or per-scrape `COUNT(*)` queries against `outbox_events` could add unnecessary database load as the table grows. Add queue depth only when an operational requirement warrants a dedicated, bounded query or sampling mechanism.
- **Process/runtime metrics (`go_*`, `process_*`) are not included** because the current implementation avoids adding third-party Prometheus client dependencies.
- **No Grafana dashboards** are provisioned in this repository yet.

## Distributed trace propagation

Trace context flows across asynchronous boundaries without coupling core domain packages (`internal/agreement`, `internal/reconciliation`) to OpenTelemetry SDKs, exporters, or vendors:

1. **HTTP boundary (`internal/platform/httpapi`):** `TraceMiddleware` extracts incoming `traceparent` / `tracestate` headers via `internal/platform/tracing` (`propagation.TraceContext`), starts a server span with bounded route attributes, and preserves the existing `X-Request-ID` middleware contract. Outbound HTTP clients can wrap their transport with `tracing.NewHTTPTransport` to inject W3C headers on cloned requests.
2. **Transactional outbox (`migrations/0006_outbox_trace_context`, `internal/workflow/outbox`):** Validated nullable `traceparent` and `tracestate` columns persist alongside each outbox event so trace correlation survives process restarts. PostgreSQL `CHECK` constraints enforce version `00` format, non-zero trace/span IDs, and bounded `tracestate` values (≤ 512 bytes, no control characters, only when `traceparent` is present). Trace context is intentionally excluded from `Enqueue` idempotency equality so retries with a new `traceparent` do not trigger false `ErrIdempotencyConflict` errors; the original stored trace context is preserved.
3. **Worker boundary (`internal/workflow/outbox`, `services/worker`):** The worker emits an `outbox.claim` span for batch claiming, restores the persisted W3C trace context for each event, and creates `outbox.process` (parented to the persisted trace context and linked to `outbox.claim`), `outbox.handler`, and `outbox.ack` or `outbox.failure` spans. Outcome spans derive from a bounded `context.Background()` carrying only the `outbox.process` span context so graceful shutdown cancellation does not interrupt `Ack`/`Fail` persistence or break trace continuity.
4. **SDK & exporter boundary (`internal/platform/tracing/otelsetup`):** Only `services/api/main.go` and `services/worker/main.go` import the OpenTelemetry SDK and OTLP/HTTP exporter. Domain packages contain no `go.opentelemetry.io/...` imports; `httpapi` and `outbox` use only the OpenTelemetry API and `internal/platform/tracing`.

## Configuration

Tracing is **disabled by default** and uses a no-op tracer provider so startup does not require a collector.

| Variable | Default | Description |
| --- | --- | --- |
| `OTEL_TRACING_ENABLED` | `false` | Set to `true` to enable OTLP/HTTP trace export. |
| `OTEL_SDK_DISABLED` | `false` | Standard OpenTelemetry kill switch; when `true`, forces tracing off even if `OTEL_TRACING_ENABLED=true`. |
| `OTEL_SERVICE_NAME` | `accordrail-api` / `accordrail-worker` | Optional override for the `service.name` resource attribute. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | *(empty)* | OTLP/HTTP collector URL (e.g., `http://localhost:4318`). Must be `http://` or `https://` without embedded credentials. If unset when enabled, services log a warning and fall back to a no-op tracer. |
| `OTEL_TRACES_SAMPLER_ARG` | `1.0` | Head-sampling ratio in `[0, 1]` used with `ParentBased(TraceIDRatioBased)`. |

Example with a local OpenTelemetry Collector or Jaeger OTLP/HTTP receiver:

```sh
OTEL_TRACING_ENABLED=true \
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 \
OTEL_TRACES_SAMPLER_ARG=1.0 \
go run ./services/api
```

Exporter initialization errors, unreachable collectors, and background export failures fail open: services log a safe warning without raw payloads, headers, or credentials and continue serving business traffic.

## Invalid header policy

Malformed, duplicate, oversized, or non-compliant W3C Trace Context headers are **ignored safely** rather than rejected with `400 Bad Request` or failing database transactions:

- Invalid or duplicate `traceparent` headers drop both `traceparent` and `tracestate` and fall back to a local root span.
- Invalid or oversized `tracestate` headers (> 512 bytes or failing W3C grammar/control-character checks) are dropped while preserving a valid `traceparent`.
- Raw header values are **never** logged or attached to spans. Only boolean indicators (`invalid_traceparent`, `invalid_tracestate`) are logged.
- In `outbox.Store.Enqueue`, invalid explicit `traceparent`/`tracestate` fields are stored as `NULL` rather than aborting the caller's transaction.

## Telemetry security

Logs, spans, and future metric labels must carry operation and correlation context but **never** credentials, tokens, authorization headers, raw request/event payloads, query strings, raw unmatched URL paths, organization IDs, aggregate IDs, idempotency keys, event IDs, or raw error text. Span error statuses use bounded static categories (e.g., `http_server_error`, `claim_failed`, `handler_failed`, `no_handler`, `lease_lost`, `ack_failed`, `fail_update_failed`).

Grafana dashboards remain planned until operational requirements warrant their deployment.
