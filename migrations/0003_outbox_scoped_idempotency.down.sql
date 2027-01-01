-- Prevent concurrent inserts between checking for duplicates and restoring the
-- old constraint. The migration runner executes this in a transaction.
LOCK TABLE outbox_events IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM outbox_events
        GROUP BY idempotency_key
        HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION 'cannot restore global outbox idempotency: duplicate keys exist across scopes'
            USING ERRCODE = '23505';
    END IF;
END $$;

ALTER TABLE outbox_events
    ADD CONSTRAINT outbox_events_idempotency_key_key UNIQUE (idempotency_key);

DROP INDEX idx_outbox_events_org_idempotency_key;
DROP INDEX idx_outbox_events_global_idempotency_key;
