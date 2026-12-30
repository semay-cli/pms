-- Telemetry for the Monitoring page (used when TELEMETRY_STORE=postgres, the
-- default). Rows are short-lived: the server deletes everything older than
-- the retention (TELEMETRY_RETENTION, default 48h, changeable in the UI).

-- One row per metric series, instance and minute. Histograms keep fixed
-- latency buckets (telemetry.Bounds, non-cumulative); gauges store one sample
-- per flush as count=1, sum=value.
CREATE TABLE IF NOT EXISTS telemetry_metrics (
    bucket     TIMESTAMPTZ      NOT NULL,
    name       TEXT             NOT NULL,
    labels_key TEXT             NOT NULL,             -- canonical "k=v,k=v" (unique key)
    labels     JSONB            NOT NULL DEFAULT '{}',
    instance   TEXT             NOT NULL,
    count      BIGINT           NOT NULL DEFAULT 0,
    sum        DOUBLE PRECISION NOT NULL DEFAULT 0,
    max        DOUBLE PRECISION NOT NULL DEFAULT 0,
    buckets    BIGINT[],
    PRIMARY KEY (name, labels_key, instance, bucket)
);
CREATE INDEX IF NOT EXISTS telemetry_metrics_bucket ON telemetry_metrics (bucket);
CREATE INDEX IF NOT EXISTS telemetry_metrics_name_bucket ON telemetry_metrics (name, bucket);

-- Captured log lines (level >= the configured capture level).
CREATE TABLE IF NOT EXISTS telemetry_logs (
    id       BIGSERIAL PRIMARY KEY,
    ts       TIMESTAMPTZ NOT NULL,
    level    TEXT        NOT NULL,
    logger   TEXT        NOT NULL DEFAULT '',
    message  TEXT        NOT NULL,
    caller   TEXT        NOT NULL DEFAULT '',
    instance TEXT        NOT NULL DEFAULT '',
    fields   JSONB       NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS telemetry_logs_ts ON telemetry_logs (ts);

-- Settings changed from the Monitoring page (one row). NULL = use the env default.
CREATE TABLE IF NOT EXISTS telemetry_settings (
    id               SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    retention_hours  INT,
    log_level        TEXT,
    updated_by       TEXT        NOT NULL DEFAULT '',
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_pruned_at   TIMESTAMPTZ,
    last_pruned_rows BIGINT      NOT NULL DEFAULT 0
);
INSERT INTO telemetry_settings (id) VALUES (1) ON CONFLICT DO NOTHING;
