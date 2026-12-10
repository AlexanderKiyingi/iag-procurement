-- Soft threshold alerts for budget burn (advisory; hard refuse unchanged).
-- Idempotent per budget × threshold × period so repeats do not spam the inbox.

CREATE TABLE IF NOT EXISTS budget_alert_sent (
    budget_id      UUID NOT NULL REFERENCES budgets (id) ON DELETE CASCADE,
    threshold_pct  NUMERIC(5, 2) NOT NULL,
    period         TEXT NOT NULL DEFAULT '',
    sent_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (budget_id, threshold_pct, period)
);

CREATE INDEX IF NOT EXISTS idx_budget_alert_sent_budget
    ON budget_alert_sent (budget_id);
