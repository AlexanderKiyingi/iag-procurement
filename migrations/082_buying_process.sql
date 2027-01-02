-- 082: the buying process steps kept beside the records, and petty cash.
--
--   * requisition_cash_checks: Finance's word on whether the money will be
--     there. The latest one counts; earlier ones are kept.
--   * rfqs.method, rfq_openings, rfq_recommendations: how suppliers were
--     asked, who opened the offers together, and whom the committee
--     recommended. The latest recommendation counts.
--   * po_file_closures: an order whose file Procurement has closed.
--   * petty_cash_vouchers: small purchases that skip the ten steps.
--
-- Two rules can make approvals wait for these (PROCUREMENT_REQUIRE_CASH_CHECK,
-- PROCUREMENT_REQUIRE_AWARD_APPROVAL); both are off. Safe to run twice.

CREATE TABLE IF NOT EXISTS requisition_cash_checks (
    id BIGSERIAL PRIMARY KEY,
    requisition_id UUID NOT NULL REFERENCES requisitions (id) ON DELETE CASCADE,
    result TEXT NOT NULL CHECK (result IN ('confirmed', 'waiting', 'stopped')),
    amount NUMERIC NOT NULL,
    currency TEXT NOT NULL,
    pay_by DATE,
    note TEXT NOT NULL DEFAULT '',
    checked_by TEXT NOT NULL DEFAULT '',
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_requisition_cash_checks_latest ON requisition_cash_checks (requisition_id, id DESC);

ALTER TABLE rfqs ADD COLUMN IF NOT EXISTS method TEXT NOT NULL DEFAULT 'RFQ';

CREATE TABLE IF NOT EXISTS rfq_openings (
    rfq_id UUID PRIMARY KEY REFERENCES rfqs (id) ON DELETE CASCADE,
    members TEXT[] NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    offers INTEGER NOT NULL,
    recorded_by TEXT NOT NULL DEFAULT '',
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS rfq_recommendations (
    id BIGSERIAL PRIMARY KEY,
    rfq_id UUID NOT NULL REFERENCES rfqs (id) ON DELETE CASCADE,
    amounts JSONB NOT NULL,
    base_total NUMERIC NOT NULL,
    reason TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected')),
    recommended_by TEXT NOT NULL DEFAULT '',
    recommended_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at TIMESTAMPTZ,
    decision_note TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_rfq_recommendations_latest ON rfq_recommendations (rfq_id, id DESC);

CREATE TABLE IF NOT EXISTS po_file_closures (
    po_id UUID PRIMARY KEY REFERENCES purchase_orders (id) ON DELETE CASCADE,
    note TEXT NOT NULL DEFAULT '',
    closed_by TEXT NOT NULL DEFAULT '',
    closed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS petty_cash_vouchers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    doc_no TEXT,
    dept TEXT NOT NULL,
    supplier TEXT NOT NULL,
    purpose TEXT NOT NULL,
    amount NUMERIC NOT NULL CHECK (amount > 0),
    spent_on DATE NOT NULL,
    status TEXT NOT NULL DEFAULT 'Pending approval' CHECK (status IN ('Pending approval', 'Approved', 'Rejected', 'Paid')),
    requested_by TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at TIMESTAMPTZ,
    decision_note TEXT NOT NULL DEFAULT '',
    receipt_no TEXT NOT NULL DEFAULT '',
    paid_by TEXT NOT NULL DEFAULT '',
    paid_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS petty_cash_vouchers_doc_no_key ON petty_cash_vouchers (doc_no) WHERE doc_no IS NOT NULL;
