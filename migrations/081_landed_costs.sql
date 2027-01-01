-- 081: landed costs: freight, duty and other costs of bringing goods in.
--
--   * landed_costs: one document, Draft until posted. Posting tells the
--     warehouse, which adds the cost to the value of the goods, and finance
--     books what the warehouse did.
--   * landed_cost_receipts: the posted goods receipts it is for, with what the
--     warehouse said became of the amount.
--   * landed_cost_charges: what was paid, in the currency it was paid in.
--   * landed_cost_shares: each received line's part, with the quantity and
--     value it was worked out on, in the base currency.
--
-- Nothing uses these until PROCUREMENT_LANDED_COSTS is on. Safe to run twice.

CREATE TABLE IF NOT EXISTS landed_costs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    doc_no TEXT,
    status TEXT NOT NULL DEFAULT 'Draft' CHECK (status IN ('Draft', 'Posted', 'Cancelled')),
    basis TEXT NOT NULL DEFAULT 'value' CHECK (basis IN ('value', 'quantity')),
    currency TEXT NOT NULL,
    total NUMERIC NOT NULL DEFAULT 0,
    notes TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    posted_by TEXT NOT NULL DEFAULT '',
    posted_at TIMESTAMPTZ,
    cancelled_by TEXT NOT NULL DEFAULT '',
    cancelled_at TIMESTAMPTZ,
    cancel_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS landed_costs_doc_no_key ON landed_costs (doc_no) WHERE doc_no IS NOT NULL;

CREATE TABLE IF NOT EXISTS landed_cost_receipts (
    landed_cost_id UUID NOT NULL REFERENCES landed_costs (id) ON DELETE CASCADE,
    grn_id UUID NOT NULL REFERENCES grns (id) ON DELETE RESTRICT,
    outcome TEXT NOT NULL DEFAULT '',
    outcome_note TEXT NOT NULL DEFAULT '',
    stock_amount NUMERIC NOT NULL DEFAULT 0,
    used_amount NUMERIC NOT NULL DEFAULT 0,
    unapplied_amount NUMERIC NOT NULL DEFAULT 0,
    outcome_at TIMESTAMPTZ,
    PRIMARY KEY (landed_cost_id, grn_id)
);

CREATE INDEX IF NOT EXISTS idx_landed_cost_receipts_grn ON landed_cost_receipts (grn_id);

CREATE TABLE IF NOT EXISTS landed_cost_charges (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    landed_cost_id UUID NOT NULL REFERENCES landed_costs (id) ON DELETE CASCADE,
    position INTEGER NOT NULL DEFAULT 0,
    description TEXT NOT NULL CHECK (description <> ''),
    vendor_id UUID REFERENCES vendors (id) ON DELETE RESTRICT,
    reference TEXT NOT NULL DEFAULT '',
    currency TEXT NOT NULL,
    amount NUMERIC NOT NULL CHECK (amount > 0),
    fx_rate_to_base NUMERIC NOT NULL CHECK (fx_rate_to_base > 0),
    base_amount NUMERIC NOT NULL CHECK (base_amount > 0)
);

CREATE INDEX IF NOT EXISTS idx_landed_cost_charges_parent ON landed_cost_charges (landed_cost_id);

CREATE TABLE IF NOT EXISTS landed_cost_shares (
    landed_cost_id UUID NOT NULL REFERENCES landed_costs (id) ON DELETE CASCADE,
    grn_line_id INTEGER NOT NULL REFERENCES grn_lines (id) ON DELETE CASCADE,
    qty NUMERIC NOT NULL,
    value NUMERIC NOT NULL,
    amount NUMERIC NOT NULL,
    PRIMARY KEY (landed_cost_id, grn_line_id)
);
