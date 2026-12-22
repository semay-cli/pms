-- Workflow engine core schema. All objects live in the schema configured by
-- DB_SCHEMA (default "pms"); the connection's search_path points at it.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- ---------------------------------------------------------------- definitions
CREATE TABLE workflows (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    key         TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    tags        TEXT[] NOT NULL DEFAULT '{}',
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE workflow_versions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id     UUID NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    version         INT  NOT NULL,
    status          TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','published','archived')),
    start_stage_key TEXT NOT NULL DEFAULT '',
    -- settings: sample_payload, compensation_stage_key, input_schema, viewport ...
    settings        JSONB NOT NULL DEFAULT '{}'::jsonb,
    changelog       TEXT NOT NULL DEFAULT '',
    created_by      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_by    TEXT,
    published_at    TIMESTAMPTZ,
    UNIQUE (workflow_id, version)
);
CREATE INDEX idx_wf_versions_wf ON workflow_versions(workflow_id, status);

CREATE TABLE stages (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    version_id   UUID NOT NULL REFERENCES workflow_versions(id) ON DELETE CASCADE,
    key          TEXT NOT NULL,
    name         TEXT NOT NULL,
    type         TEXT NOT NULL,
    description  TEXT NOT NULL DEFAULT '',
    -- type specific configuration (url, method, envelope, sql, branches ...)
    config       JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- {max_retries, backoff_ms, backoff_multiplier, max_backoff_ms}
    retry_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
    timeout_ms   INT  NOT NULL DEFAULT 0,
    -- canvas position {x,y}
    position     JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- last live-test response, used by the UI variable picker
    sample_response JSONB,
    sort_order   INT NOT NULL DEFAULT 0,
    UNIQUE (version_id, key)
);

CREATE TABLE transitions (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    version_id     UUID NOT NULL REFERENCES workflow_versions(id) ON DELETE CASCADE,
    from_stage_key TEXT NOT NULL,
    to_stage_key   TEXT NOT NULL,
    -- outcome emitted by the source stage: success | failure | approved |
    -- rejected | timeout | <decision branch name> | * (any)
    trigger        TEXT NOT NULL DEFAULT 'success',
    label          TEXT NOT NULL DEFAULT '',
    priority       INT  NOT NULL DEFAULT 0
);
CREATE INDEX idx_transitions_from ON transitions(version_id, from_stage_key);

-- Input mappings ("kind=input": stage local variables exposed as input.<name>)
-- and output extractors ("kind=output": named values pulled from the response).
CREATE TABLE stage_mappings (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stage_id      UUID NOT NULL REFERENCES stages(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL CHECK (kind IN ('input','output')),
    name          TEXT NOT NULL,
    expression    TEXT NOT NULL,
    default_value JSONB,
    sort_order    INT NOT NULL DEFAULT 0
);
CREATE INDEX idx_stage_mappings_stage ON stage_mappings(stage_id);

-- Reusable named database connections for "database" stages.
CREATE TABLE connections (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL UNIQUE,
    driver      TEXT NOT NULL DEFAULT 'postgres' CHECK (driver IN ('postgres','mysql')),
    dsn         TEXT NOT NULL,
    read_only   BOOLEAN NOT NULL DEFAULT false,
    description TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Global variables / secrets available to every template as vars.<key>.
CREATE TABLE variables (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    key         TEXT NOT NULL UNIQUE,
    value       TEXT NOT NULL DEFAULT '',
    is_secret   BOOLEAN NOT NULL DEFAULT false,
    description TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ------------------------------------------------------------------- runtime
CREATE TABLE orders (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reference         TEXT NOT NULL UNIQUE,
    external_ref      TEXT,
    idempotency_key   TEXT UNIQUE,
    workflow_id       UUID NOT NULL REFERENCES workflows(id),
    version_id        UUID NOT NULL REFERENCES workflow_versions(id),
    workflow_key      TEXT NOT NULL,
    version           INT  NOT NULL,
    status            TEXT NOT NULL,
    business_status   TEXT NOT NULL DEFAULT '',
    current_stage_key TEXT NOT NULL DEFAULT '',
    failed_stage_key  TEXT NOT NULL DEFAULT '',
    payload           JSONB NOT NULL DEFAULT '{}'::jsonb,
    context           JSONB NOT NULL DEFAULT '{}'::jsonb,
    metadata          JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- incremented on retry/cancel; queued messages carrying an older value are dropped
    run_seq           INT  NOT NULL DEFAULT 1,
    step_count        INT  NOT NULL DEFAULT 0,
    error             TEXT NOT NULL DEFAULT '',
    cancel_reason     TEXT NOT NULL DEFAULT '',
    cancelled_by      TEXT NOT NULL DEFAULT '',
    created_by        TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at      TIMESTAMPTZ
);
CREATE INDEX idx_orders_status ON orders(status, updated_at DESC);
CREATE INDEX idx_orders_workflow ON orders(workflow_key, created_at DESC);
CREATE INDEX idx_orders_external_ref ON orders(external_ref);

CREATE TABLE stage_executions (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id         UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    stage_key        TEXT NOT NULL,
    stage_name       TEXT NOT NULL DEFAULT '',
    stage_type       TEXT NOT NULL,
    attempt          INT  NOT NULL DEFAULT 1,
    run_seq          INT  NOT NULL DEFAULT 1,
    -- id of the broker message that triggered it (dedupe of redeliveries)
    trigger_msg_id   TEXT UNIQUE,
    status           TEXT NOT NULL,
    outcome          TEXT NOT NULL DEFAULT '',
    input            JSONB,
    resolved_request JSONB,
    raw_response     JSONB,
    output           JSONB,
    error            TEXT NOT NULL DEFAULT '',
    is_compensation  BOOLEAN NOT NULL DEFAULT false,
    actor            TEXT NOT NULL DEFAULT '',
    started_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at      TIMESTAMPTZ,
    duration_ms      BIGINT
);
CREATE INDEX idx_stage_exec_order ON stage_executions(order_id, started_at);

CREATE TABLE approval_tasks (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id        UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    execution_id    UUID REFERENCES stage_executions(id) ON DELETE SET NULL,
    stage_key       TEXT NOT NULL,
    stage_name      TEXT NOT NULL DEFAULT '',
    run_seq         INT  NOT NULL DEFAULT 1,
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected','expired','cancelled')),
    approver_roles  TEXT[] NOT NULL DEFAULT '{}',
    title           TEXT NOT NULL DEFAULT '',
    instructions    TEXT NOT NULL DEFAULT '',
    display         JSONB NOT NULL DEFAULT '[]'::jsonb,
    require_comment BOOLEAN NOT NULL DEFAULT false,
    comment         TEXT NOT NULL DEFAULT '',
    decided_by      TEXT NOT NULL DEFAULT '',
    decided_at      TIMESTAMPTZ,
    due_at          TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_approval_status ON approval_tasks(status, created_at DESC);
CREATE INDEX idx_approval_order ON approval_tasks(order_id);

-- Audit trail: every lifecycle event of an order.
CREATE TABLE order_events (
    id         BIGSERIAL PRIMARY KEY,
    order_id   UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    type       TEXT NOT NULL,
    stage_key  TEXT NOT NULL DEFAULT '',
    message    TEXT NOT NULL DEFAULT '',
    actor      TEXT NOT NULL DEFAULT '',
    data       JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_order_events_order ON order_events(order_id, id);
