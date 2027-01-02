-- Tenant-scoped evidence metadata without binary file contents or storage credentials.
-- References owning organization, commercial transaction, and optional obligation.
CREATE TABLE evidence_metadata (
    id text PRIMARY KEY CHECK (btrim(id) <> ''),
    organization_id text NOT NULL CHECK (btrim(organization_id) <> ''),
    transaction_id text NOT NULL CHECK (btrim(transaction_id) <> ''),
    obligation_id text CHECK (obligation_id IS NULL OR btrim(obligation_id) <> ''),
    object_key text NOT NULL CHECK (btrim(object_key) <> ''),
    checksum_sha256 char(64) NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'),
    size_bytes bigint NOT NULL CHECK (size_bytes >= 0),
    media_type text NOT NULL CHECK (btrim(media_type) <> ''),
    submitter_id text NOT NULL CHECK (btrim(submitter_id) <> ''),
    source text NOT NULL CHECK (btrim(source) <> ''),
    verification_status text NOT NULL CHECK (
        verification_status IN ('pending', 'verified', 'rejected', 'superseded')
    ),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uq_evidence_metadata_object_key UNIQUE (object_key)
);

CREATE INDEX idx_evidence_metadata_org_tx_created
    ON evidence_metadata (organization_id, transaction_id, created_at DESC, id DESC);

CREATE INDEX idx_evidence_metadata_org_obligation_created
    ON evidence_metadata (organization_id, obligation_id, created_at DESC, id DESC)
    WHERE obligation_id IS NOT NULL;

CREATE INDEX idx_evidence_metadata_org_status_created
    ON evidence_metadata (organization_id, verification_status, created_at DESC, id DESC);
