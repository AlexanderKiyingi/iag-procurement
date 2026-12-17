-- Client events (failed saves and loads the frontend reports) land in
-- audit_entries. Repeats inside a short window are merged, which needs a
-- lookup by user + action + time.
CREATE INDEX IF NOT EXISTS idx_audit_entries_user_action_ts
    ON audit_entries (username, action, ts DESC);
