-- 073: the procurement app's own settings (request-email contacts, enabled
-- tabs, company details, document terms, ...), kept beside its records.
-- (072 is held by open PR #43.)
--
-- They lived on the legacy Go API, which this deployment retired, so nothing
-- the Settings pages changed was kept. One row per setting name; revision
-- counts the saves, so two editors cannot overwrite each other unseen.
-- Additive only.
CREATE TABLE IF NOT EXISTS app_settings (
    name        TEXT PRIMARY KEY,
    value       JSONB NOT NULL,
    revision    BIGINT NOT NULL DEFAULT 1,
    updated_by  TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
