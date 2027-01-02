ALTER TABLE outbox_events
    DROP CONSTRAINT IF EXISTS chk_outbox_tracestate_valid,
    DROP CONSTRAINT IF EXISTS chk_outbox_traceparent_nonzero,
    DROP CONSTRAINT IF EXISTS chk_outbox_traceparent_format,
    DROP COLUMN IF EXISTS tracestate,
    DROP COLUMN IF EXISTS traceparent;
