-- 043: budget alert emails, sent after commit.
--
-- Budget threshold alerts (budget.threshold) and the finance over-commitment
-- alert (procurement.budget.overcommitted) are raised inside the ledger
-- transaction. That transaction now also writes one row here per alert, so the
-- email is recorded atomically with the in-app notification and the balance
-- change; a background dispatcher sends pending rows through the central
-- iag-notifications service once the transaction has committed. Recipients are
-- resolved at send time from BUDGET_ALERT_EMAILS and BUDGET_ALERT_EMAILS_<DEPT>.
--
-- status: pending -> sent | skipped (no recipients configured) | failed (gave
-- up after repeated dispatch errors). next_attempt_at doubles as a claim lease
-- so two replicas never send the same row at once.

CREATE TABLE IF NOT EXISTS budget_alert_emails (
    id BIGSERIAL PRIMARY KEY,
    notification_id BIGINT,
    event_type TEXT NOT NULL,
    budget_id UUID,
    dept TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    recipients TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at TIMESTAMPTZ,
    CONSTRAINT budget_alert_emails_status_chk CHECK (status IN ('pending', 'sent', 'skipped', 'failed'))
);

CREATE INDEX IF NOT EXISTS budget_alert_emails_due_idx
    ON budget_alert_emails (next_attempt_at, id) WHERE status = 'pending';
