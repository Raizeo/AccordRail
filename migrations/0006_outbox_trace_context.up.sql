-- Add validated W3C Trace Context fields to outbox_events so trace correlation
-- survives process restarts and asynchronous worker execution.
-- Both columns remain nullable so untraced or disabled-tracing flows are unaffected.
ALTER TABLE outbox_events
    ADD COLUMN traceparent text,
    ADD COLUMN tracestate text,
    ADD CONSTRAINT chk_outbox_traceparent_format CHECK (
        traceparent IS NULL
        OR traceparent ~ '^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$'
    ),
    ADD CONSTRAINT chk_outbox_traceparent_nonzero CHECK (
        traceparent IS NULL
        OR (
            substring(traceparent FROM 4 FOR 32) <> '00000000000000000000000000000000'
            AND substring(traceparent FROM 37 FOR 16) <> '0000000000000000'
        )
    ),
    ADD CONSTRAINT chk_outbox_tracestate_valid CHECK (
        tracestate IS NULL
        OR (
            traceparent IS NOT NULL
            AND length(tracestate) > 0
            AND length(tracestate) <= 512
            AND tracestate !~ '[[:cntrl:]]'
        )
    );
