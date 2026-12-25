-- Live (in-place) edits of published versions.
-- revision counts edits of one version (1 = as published). Every live edit
-- keeps a snapshot of the definition it replaced, so changes can be audited
-- and rolled back.
ALTER TABLE workflow_versions
    ADD COLUMN IF NOT EXISTS revision  INT NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS edited_by TEXT,
    ADD COLUMN IF NOT EXISTS edited_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS workflow_version_revisions (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    version_id  UUID NOT NULL REFERENCES workflow_versions(id) ON DELETE CASCADE,
    revision    INT  NOT NULL,             -- the revision this snapshot WAS
    definition  JSONB NOT NULL,            -- start_stage_key, settings, stages, transitions
    replaced_by TEXT NOT NULL,             -- who made the edit that replaced it
    note        TEXT NOT NULL DEFAULT '',
    replaced_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (version_id, revision)
);

-- which revision of the definition each stage execution ran with
ALTER TABLE stage_executions ADD COLUMN IF NOT EXISTS version_revision INT;
