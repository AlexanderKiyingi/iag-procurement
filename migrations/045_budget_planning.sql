-- 045: budget planning — the procurement workspace's Budgets planning tabs.
--
-- One planning chain hangs off each budget allocation (a budgets row):
--   objectives → weekly activities → budget work lines (monthly qty × unit cost)
--   → procurement plan items (sourcing requirements), plus advisory quarterly
--   caps. Planning reserves nothing: commitments and spend still come only from
--   requisitions, orders and invoices (budgets.committed / spent / remaining).
--
-- A requisition may point at the plan item it fulfils (optional); requests
-- without one are "unplanned" on the reports summary.

CREATE TABLE IF NOT EXISTS budget_objectives (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    budget_id   UUID NOT NULL REFERENCES budgets (id) ON DELETE CASCADE,
    ref         TEXT NOT NULL,
    title       TEXT NOT NULL,
    owner       TEXT NOT NULL DEFAULT '',
    kpi         TEXT NOT NULL DEFAULT '',
    risks       TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT budget_objectives_ref_uniq UNIQUE (budget_id, ref)
);

CREATE TABLE IF NOT EXISTS budget_activities (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    budget_id     UUID NOT NULL REFERENCES budgets (id) ON DELETE CASCADE,
    objective_id  UUID NOT NULL REFERENCES budget_objectives (id) ON DELETE RESTRICT,
    ref           TEXT NOT NULL,
    week_start    DATE NOT NULL,
    owner         TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL,
    deliverable   TEXT NOT NULL DEFAULT '',
    resources     TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'Planned'
        CHECK (status IN ('Not started', 'Planned', 'In progress', 'Done', 'Delayed')),
    recovery_date DATE,
    remarks       TEXT NOT NULL DEFAULT '',
    created_by    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT budget_activities_ref_uniq UNIQUE (budget_id, ref),
    CONSTRAINT budget_activities_monday CHECK (EXTRACT(ISODOW FROM week_start) = 1),
    CONSTRAINT budget_activities_delayed_recovery CHECK (
        status <> 'Delayed' OR (recovery_date IS NOT NULL AND recovery_date >= week_start))
);
CREATE INDEX IF NOT EXISTS budget_activities_objective_idx ON budget_activities (objective_id);

CREATE TABLE IF NOT EXISTS budget_work_lines (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    budget_id    UUID NOT NULL REFERENCES budgets (id) ON DELETE CASCADE,
    activity_id  UUID NOT NULL REFERENCES budget_activities (id) ON DELETE RESTRICT,
    ref          TEXT NOT NULL,
    category     TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL,
    unit         TEXT NOT NULL DEFAULT '',
    unit_cost    NUMERIC(18, 2) NOT NULL DEFAULT 0 CHECK (unit_cost >= 0),
    monthly_qty  NUMERIC[] NOT NULL,
    note         TEXT NOT NULL DEFAULT '',
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT budget_work_lines_ref_uniq UNIQUE (budget_id, ref),
    CONSTRAINT budget_work_lines_twelve_months CHECK (cardinality(monthly_qty) = 12)
);
CREATE INDEX IF NOT EXISTS budget_work_lines_activity_idx ON budget_work_lines (activity_id);

-- Advisory: shown beside the plan, never checked against a commitment.
CREATE TABLE IF NOT EXISTS budget_quarter_caps (
    budget_id  UUID NOT NULL REFERENCES budgets (id) ON DELETE CASCADE,
    quarter    SMALLINT NOT NULL CHECK (quarter BETWEEN 1 AND 4),
    amount     NUMERIC(18, 2) NOT NULL CHECK (amount >= 0),
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (budget_id, quarter)
);

CREATE TABLE IF NOT EXISTS procurement_plan_items (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    budget_id        UUID NOT NULL REFERENCES budgets (id) ON DELETE CASCADE,
    work_line_id     UUID NOT NULL REFERENCES budget_work_lines (id) ON DELETE RESTRICT,
    ref              TEXT NOT NULL,
    quarter          SMALLINT NOT NULL CHECK (quarter BETWEEN 1 AND 4),
    needed_by        DATE,
    item             TEXT NOT NULL,
    basis            TEXT NOT NULL DEFAULT '',
    qty              NUMERIC NOT NULL CHECK (qty > 0),
    unit             TEXT NOT NULL DEFAULT '',
    est_unit_price   NUMERIC(18, 2) NOT NULL DEFAULT 0 CHECK (est_unit_price >= 0),
    status           TEXT NOT NULL DEFAULT 'Planned'
        CHECK (status IN ('Not started', 'Planned', 'In progress', 'Done', 'Delayed')),
    owner            TEXT NOT NULL DEFAULT '',
    note             TEXT NOT NULL DEFAULT '',
    created_by       TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT procurement_plan_items_ref_uniq UNIQUE (budget_id, ref)
);
CREATE INDEX IF NOT EXISTS procurement_plan_items_line_idx ON procurement_plan_items (work_line_id);

-- Deleting a plan item unlinks the requests that pointed at it.
ALTER TABLE requisitions
    ADD COLUMN IF NOT EXISTS plan_item_id UUID REFERENCES procurement_plan_items (id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS requisitions_plan_item_idx ON requisitions (plan_item_id) WHERE plan_item_id IS NOT NULL;
