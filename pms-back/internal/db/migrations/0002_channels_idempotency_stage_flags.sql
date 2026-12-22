-- Channels, request idempotency and per-stage operator flags.

-- ------------------------------------------------------------------ channels
-- Where orders come from (web UI, mobile app, partner API, batch import...).
-- Only enabled channels may initiate orders; allowed_workflows restricts a
-- channel to some workflow keys (empty = any workflow).
CREATE TABLE channels (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    key               TEXT NOT NULL UNIQUE,
    name              TEXT NOT NULL,
    description       TEXT NOT NULL DEFAULT '',
    enabled           BOOLEAN NOT NULL DEFAULT true,
    allowed_workflows TEXT[] NOT NULL DEFAULT '{}',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The default channel (DEFAULT_CHANNEL=api) and the one the UI sends.
INSERT INTO channels(key, name, description) VALUES
    ('api', 'Direct API', 'Callers that do not identify a channel (DEFAULT_CHANNEL)'),
    ('web', 'Web console', 'Orders started from the PMS UI')
ON CONFLICT (key) DO NOTHING;

-- Existing orders are attributed to the default channel.
ALTER TABLE orders ADD COLUMN channel TEXT NOT NULL DEFAULT 'api';
CREATE INDEX idx_orders_channel ON orders(channel, created_at DESC);

-- Initiate idempotency keys are scoped per channel, and remember a fingerprint
-- of the request so a reused key with a different body is rejected (422).
ALTER TABLE orders DROP CONSTRAINT IF EXISTS orders_idempotency_key_key;
ALTER TABLE orders ADD COLUMN idempotency_fingerprint TEXT;
CREATE UNIQUE INDEX uq_orders_channel_idem ON orders(channel, idempotency_key) WHERE idempotency_key IS NOT NULL;

-- ------------------------------------------------- request idempotency keys
-- Idempotency-Key header on operation endpoints (retry, cancel, skip, resume,
-- approval decisions, admin writes). The first request stores its response;
-- repeats with the same key replay it.
CREATE TABLE idempotency_keys (
    scope         TEXT NOT NULL,          -- caller (principal subject)
    key           TEXT NOT NULL,
    method        TEXT NOT NULL,
    path          TEXT NOT NULL,
    fingerprint   TEXT NOT NULL,          -- sha256(method, path, body)
    state         TEXT NOT NULL DEFAULT 'processing' CHECK (state IN ('processing','completed')),
    status_code   INT,
    content_type  TEXT NOT NULL DEFAULT '',
    response_body BYTEA,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at  TIMESTAMPTZ,
    expires_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (scope, key)
);
CREATE INDEX idx_idempotency_expires ON idempotency_keys(expires_at);

-- ------------------------------------------------------------- stage flags
-- Operator controls per stage (defaults keep the previous behaviour):
--   skippable=false  -> POST /orders/:id/skip is refused for this stage
--   retryable=false  -> no automatic retries and no manual retry/resume of it
ALTER TABLE stages ADD COLUMN skippable BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE stages ADD COLUMN retryable BOOLEAN NOT NULL DEFAULT true;
