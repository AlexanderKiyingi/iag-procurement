-- 074: budget control levels from Finance, and a record of every overspend.
--
-- Finance sets, per department (and optionally per account), how a budget is
-- enforced: hard (refuse past a tolerance), warn (allow, mark, alert) or off
-- (allow, record only). It publishes finance.budget.control_changed; this
-- table mirrors it. A row with dept '' is the entity-wide default; a row with
-- account_code '' covers the whole department, checked against the
-- department's month total across all its accounts. With no row at all the
-- built-in default is warn. Additive only; safe to run twice.
CREATE TABLE IF NOT EXISTS budget_controls (
    entity_id        TEXT NOT NULL DEFAULT '',
    dept             TEXT NOT NULL DEFAULT '',
    account_code     TEXT NOT NULL DEFAULT '',
    level            TEXT NOT NULL CHECK (level IN ('hard', 'warn', 'off')),
    tolerance_pct    NUMERIC(7,4) NOT NULL DEFAULT 0 CHECK (tolerance_pct >= 0 AND tolerance_pct <= 100),
    tolerance_amount NUMERIC(20,2) NOT NULL DEFAULT 0 CHECK (tolerance_amount >= 0),
    finance_version  BIGINT NOT NULL DEFAULT 0,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (entity_id, dept, account_code)
);

-- Versions of controls Finance removed, so a late "set" event cannot bring a
-- removed control back.
CREATE TABLE IF NOT EXISTS budget_control_removals (
    entity_id       TEXT NOT NULL DEFAULT '',
    dept            TEXT NOT NULL DEFAULT '',
    account_code    TEXT NOT NULL DEFAULT '',
    finance_version BIGINT NOT NULL,
    removed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (entity_id, dept, account_code)
);

-- One row each time a request or order reserved more than its budget had
-- left (under warn or off, or within a hard stop's tolerance). The latest row
-- for a document is what the app shows as "Over budget".
CREATE TABLE IF NOT EXISTS budget_overruns (
    id             BIGSERIAL PRIMARY KEY,
    doc_kind       TEXT NOT NULL CHECK (doc_kind IN ('requisition', 'purchase_order')),
    doc_id         UUID NOT NULL,
    budget_id      UUID,
    dept           TEXT NOT NULL DEFAULT '',
    period         TEXT NOT NULL DEFAULT '',
    basis          TEXT NOT NULL DEFAULT 'line' CHECK (basis IN ('line', 'department')),
    level          TEXT NOT NULL CHECK (level IN ('hard', 'warn', 'off')),
    amount         NUMERIC(20,2) NOT NULL,
    available      NUMERIC(20,2) NOT NULL,
    over_by        NUMERIC(20,2) NOT NULL,
    tolerance      NUMERIC(20,2) NOT NULL DEFAULT 0,
    actor          TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_budget_overruns_doc ON budget_overruns (doc_kind, doc_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_budget_overruns_dept_period ON budget_overruns (dept, period);
