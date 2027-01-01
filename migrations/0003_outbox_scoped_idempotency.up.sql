-- Keep tenant keys independent while preserving global deduplication for
-- system events (which have no organization).
ALTER TABLE outbox_events
    DROP CONSTRAINT outbox_events_idempotency_key_key;

CREATE UNIQUE INDEX idx_outbox_events_org_idempotency_key
    ON outbox_events (organization_id, idempotency_key)
    WHERE organization_id IS NOT NULL;

CREATE UNIQUE INDEX idx_outbox_events_global_idempotency_key
    ON outbox_events (idempotency_key)
    WHERE organization_id IS NULL;
