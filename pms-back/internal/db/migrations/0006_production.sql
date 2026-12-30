-- Production hardening: durable outbox, rate limits, audit log, webhooks,
-- approval escalation, indexes for the hot list queries.

-- Transactional outbox: broker messages and lifecycle events are written in
-- the same transaction as the state change, then published. The relay
-- republishes rows whose fast-path publish did not happen (crash, broker down).
CREATE TABLE IF NOT EXISTS outbox (
    id           BIGSERIAL PRIMARY KEY,
    kind         TEXT        NOT NULL CHECK (kind IN ('message','event')),
    routing_key  TEXT        NOT NULL DEFAULT '',   -- event key for kind=event
    payload      JSONB       NOT NULL,
    available_at TIMESTAMPTZ NOT NULL DEFAULT now(), -- delayed messages: when they are due
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    leased_until TIMESTAMPTZ,
    attempts     INT         NOT NULL DEFAULT 0,
    last_error   TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS outbox_created_idx ON outbox (created_at);

-- Approval escalation: after escalate_at the task is also offered to
-- escalate_roles (event approval.escalated).
ALTER TABLE approval_tasks ADD COLUMN IF NOT EXISTS escalate_at    TIMESTAMPTZ;
ALTER TABLE approval_tasks ADD COLUMN IF NOT EXISTS escalate_roles TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE approval_tasks ADD COLUMN IF NOT EXISTS escalated_at   TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_approval_due ON approval_tasks (due_at) WHERE status = 'pending' AND due_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_approval_escalate ON approval_tasks (escalate_at) WHERE status = 'pending' AND escalated_at IS NULL AND escalate_at IS NOT NULL;

-- Fixed-window rate limit counters, shared by all API instances.
CREATE TABLE IF NOT EXISTS rate_limits (
    key          TEXT        NOT NULL,
    window_start TIMESTAMPTZ NOT NULL,
    count        INT         NOT NULL DEFAULT 0,
    PRIMARY KEY (key, window_start)
);

-- ORDER_RETENTION: finished orders are deleted by completed_at.
CREATE INDEX IF NOT EXISTS idx_orders_completed ON orders (completed_at) WHERE completed_at IS NOT NULL;
-- order list filters: status + workflow, newest first; failed stage (bulk actions)
CREATE INDEX IF NOT EXISTS idx_orders_status_created ON orders (status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_orders_failed_stage ON orders (workflow_key, failed_stage_key) WHERE status = 'FAILED';

-- Audit trail of mutating API calls (who changed what). No bodies are stored.
CREATE TABLE IF NOT EXISTS audit_log (
    id         BIGSERIAL PRIMARY KEY,
    at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor      TEXT NOT NULL DEFAULT '',
    roles      TEXT[] NOT NULL DEFAULT '{}',
    method     TEXT NOT NULL,
    route      TEXT NOT NULL,        -- pattern, e.g. /api/v1/versions/:versionId/publish
    path       TEXT NOT NULL,
    target     JSONB,                -- route params, e.g. {"versionId": "..."}
    status     INT  NOT NULL,
    request_id TEXT NOT NULL DEFAULT '',
    ip         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_audit_at ON audit_log (at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_actor ON audit_log (actor, at DESC);

-- Signed outbound webhooks for lifecycle events.
CREATE TABLE IF NOT EXISTS webhooks (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL UNIQUE,
    url         TEXT NOT NULL,
    events      TEXT[] NOT NULL DEFAULT '{}',  -- empty = all; "order.*" matches a prefix
    secret      TEXT NOT NULL DEFAULT '',       -- HMAC key (encrypted with SECRETS_KEY)
    enabled     BOOLEAN NOT NULL DEFAULT true,
    description TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS webhook_deliveries (
    id               BIGSERIAL PRIMARY KEY,
    webhook_id       UUID NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
    event            TEXT NOT NULL,
    event_id         BIGINT NOT NULL,             -- outbox id of the event (dedupe key for receivers)
    payload          JSONB NOT NULL,
    status           TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','delivered','failed')),
    attempts         INT NOT NULL DEFAULT 0,
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_status_code INT,
    last_error       TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at     TIMESTAMPTZ,
    UNIQUE (webhook_id, event_id)
);
CREATE INDEX IF NOT EXISTS idx_webhook_due ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_hook ON webhook_deliveries (webhook_id, id DESC);
