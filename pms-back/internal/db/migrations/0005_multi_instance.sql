-- Running several server instances safely.

-- Fencing token of the worker that currently owns a running execution. A
-- redelivered message may take over an execution whose worker died (crash,
-- rolling deploy); the old worker's late result is then discarded because
-- its token no longer matches.
ALTER TABLE stage_executions ADD COLUMN IF NOT EXISTS claim_token UUID;

-- Failed sign-in attempts, shared by every API instance (was per process).
CREATE TABLE IF NOT EXISTS login_attempts (
    key          TEXT PRIMARY KEY,           -- "user|<ip>|<name>" or "ip|<ip>"
    failures     INT         NOT NULL DEFAULT 0,
    first_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    locked_until TIMESTAMPTZ
);
