-- 042: procurement gap remediation, phase 4 (full tender, decision D6).
--   * rfq_lines: what is being sourced, line by line (item optional, qty, uom).
--   * rfq_quote_lines: a quote's price per RFQ line (unit price, qty offered,
--     lead time). A quote's amount is derived from its lines.
--   * rfq_quotes.submitted_by / submitted_at: 'buyer' (entered by procurement)
--     or 'vendor' (self-submitted through the supplier portal). One vendor
--     quote per RFQ, replaced on resubmission.
--   * rfqs.sealed: quote prices are hidden from buyers until the due date has
--     passed (or the RFQ is closed for evaluation). Existing RFQs stay unsealed;
--     new ones default to sealed.
--   * rfqs.award_justification / awarded_quote_id: an award records why.
--   * Portal permissions procurement.view_own_rfq and
--     procurement.submit_own_quote, granted wherever view_own_po is held.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE rfqs ADD COLUMN IF NOT EXISTS sealed BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE rfqs ALTER COLUMN sealed SET DEFAULT TRUE;

ALTER TABLE rfqs
    ADD COLUMN IF NOT EXISTS award_justification TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS awarded_quote_id UUID;

CREATE TABLE IF NOT EXISTS rfq_lines (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    rfq_id UUID NOT NULL REFERENCES rfqs (id) ON DELETE CASCADE,
    line_no INTEGER NOT NULL DEFAULT 0,
    item_id UUID REFERENCES items (id),
    description TEXT NOT NULL DEFAULT '',
    qty NUMERIC NOT NULL,
    uom TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_rfq_lines_rfq ON rfq_lines (rfq_id, line_no);

ALTER TABLE rfq_quotes
    ADD COLUMN IF NOT EXISTS submitted_by TEXT NOT NULL DEFAULT 'buyer',
    ADD COLUMN IF NOT EXISTS submitted_at TIMESTAMPTZ;

UPDATE rfq_quotes SET submitted_at = created_at WHERE submitted_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS rfq_quotes_one_vendor_submission
    ON rfq_quotes (rfq_id, vendor_id) WHERE submitted_by = 'vendor';

CREATE TABLE IF NOT EXISTS rfq_quote_lines (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    quote_id UUID NOT NULL REFERENCES rfq_quotes (id) ON DELETE CASCADE,
    rfq_line_id UUID NOT NULL REFERENCES rfq_lines (id) ON DELETE CASCADE,
    unit_price NUMERIC NOT NULL,
    qty NUMERIC NOT NULL,
    lead_time_days INTEGER,
    UNIQUE (quote_id, rfq_line_id)
);

INSERT INTO auth_permissions (code, name, description) VALUES
    ('procurement.view_own_rfq', 'Can view own RFQs', 'View RFQs the vendor is invited to (supplier portal)'),
    ('procurement.submit_own_quote', 'Can submit own quote', 'Submit or replace the vendor''s own quote (supplier portal)')
ON CONFLICT (code) DO NOTHING;

INSERT INTO auth_group_permissions (group_id, permission_id)
SELECT DISTINCT gp.group_id, np.id
FROM auth_group_permissions gp
JOIN auth_permissions tp ON tp.id = gp.permission_id AND tp.code = 'procurement.view_own_po'
JOIN auth_permissions np ON np.code IN ('procurement.view_own_rfq', 'procurement.submit_own_quote')
ON CONFLICT (group_id, permission_id) DO NOTHING;
