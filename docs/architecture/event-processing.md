# Event processing architecture

The product needs durable coordination for retries, duplicate delivery, partial failures, and process restarts. The intended first implementation is PostgreSQL-backed and uses a transactional outbox; no broker or workflow engine is currently justified.

## Intended write and delivery flow

1. In one PostgreSQL transaction, persist the business state change and an outbox event.
2. A worker claims eligible rows using a concurrency-safe lease or `FOR UPDATE SKIP LOCKED` pattern.
3. A consumer applies the operation idempotently and records delivery/processing outcome.
4. Retry transient failures with bounded backoff; retain terminal failures for operator review.
5. External consumers deduplicate with stable event IDs and source references.

Business state and outbox insertion must commit together. Processing is at least once; exactly-once external effects are not assumed. External handoffs need idempotency keys and explicit reconciliation of uncertain outcomes.

The repository implements the PostgreSQL outbox schema and worker claim loop. Event envelopes, retention, ordering, poison-event handling, and external publication guarantees still need validation before the first producer is built.

## Outbox idempotency scope

A key is reserved within its organization for as long as its outbox row exists. System events (with no organization ID) use a separate global scope. Independent organizations and system events can use the same key without blocking each other or revealing another organization's keys.

Partial unique indexes enforce both scopes atomically. A retry with the same scoped key and matching event type, aggregate type, aggregate ID and JSON payload returns the existing event ID; a retry with conflicting attributes returns an idempotency conflict within that scope only. The lookup uses the same scope as the insert.

Rolling back to the previous globally unique key constraint requires that no key be shared across scopes. If duplicates exist, the migration fails without deleting rows or changing the scoped indexes. Coordinate rollback with the application version and resolve duplicates explicitly before retrying.
