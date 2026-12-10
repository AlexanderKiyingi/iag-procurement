-- 037: Budget control fixes.
--   * Envelopes carry the finance account / entity parsed from FIN codes so the
--     dept picker can match on account, and commitment events can name it.
--   * finance_allocated / carried_in split the finance plan amount from any
--     period-close carry-forward, so a later finance.budget.upserted no longer
--     overwrites a carry and a carry no longer overwrites the plan.
--   * finance_version lets the mirror ignore stale or replayed plan events.
--   * fx_rate_stamped_at freezes the rate a requisition / PO was encumbered at,
--     so releases reverse exactly what was reserved even after rates change.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE budgets ADD COLUMN IF NOT EXISTS account_code TEXT NOT NULL DEFAULT '';

ALTER TABLE budgets ADD COLUMN IF NOT EXISTS entity_id TEXT NOT NULL DEFAULT '';

ALTER TABLE budgets ADD COLUMN IF NOT EXISTS finance_allocated NUMERIC;

ALTER TABLE budgets ADD COLUMN IF NOT EXISTS carried_in NUMERIC NOT NULL DEFAULT 0;

ALTER TABLE budgets ADD COLUMN IF NOT EXISTS finance_version BIGINT NOT NULL DEFAULT 0;

-- FIN:{entity}:{period}:{account}:{cc}
UPDATE budgets
SET entity_id = split_part(code, ':', 2),
    account_code = split_part(code, ':', 4),
    finance_allocated = COALESCE(finance_allocated, allocated)
WHERE code LIKE 'FIN:%';

CREATE INDEX IF NOT EXISTS idx_budgets_dept_period_open
    ON budgets (dept, period)
    WHERE period_closed_at IS NULL;

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS fx_rate_stamped_at TIMESTAMPTZ;

ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS fx_rate_stamped_at TIMESTAMPTZ;

-- Rows already encumbered were reserved at their face value (rate 1, or the
-- rate already stamped). Freeze that so a release reverses the same amount.
UPDATE requisitions
SET fx_rate_stamped_at = NOW()
WHERE budget_committed = TRUE AND fx_rate_stamped_at IS NULL;

UPDATE purchase_orders
SET fx_rate_stamped_at = NOW()
WHERE budget_committed = TRUE AND fx_rate_stamped_at IS NULL;

-- A blank currency now means the platform base currency (UGX by default).
ALTER TABLE requisitions ALTER COLUMN currency SET DEFAULT '';

ALTER TABLE purchase_orders ALTER COLUMN currency SET DEFAULT '';
