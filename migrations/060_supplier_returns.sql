-- 060: supplier returns and claim notes.
--
-- A return sends received goods back to the supplier. Draft -> Approved ->
-- Sent -> Settled, or Cancelled. Sending is what takes the stock out (warehouse),
-- reverses the receipt's accrual (finance) and lowers the order's received
-- quantity and the budget's spend (here). A return either asks for replacement
-- goods (the order stays open for the returned quantity) or closes that part of
-- the order (the budget gets the value back and the order stops expecting it).
--
-- A claim note asks the supplier to credit an invoice already booked for goods
-- that were then returned. Finance books it as an AP credit note.
--
-- Safe to run twice. Adds only.

CREATE TABLE IF NOT EXISTS supplier_returns (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    doc_no      TEXT,
    grn_id      UUID NOT NULL REFERENCES grns(id) ON DELETE RESTRICT,
    po_id       UUID REFERENCES purchase_orders(id) ON DELETE SET NULL,
    vendor_id   UUID NOT NULL REFERENCES vendors(id),
    status      TEXT NOT NULL DEFAULT 'Draft'
                CHECK (status IN ('Draft', 'Approved', 'Sent', 'Settled', 'Cancelled')),
    -- replace: the supplier sends the goods again, the order stays open for them.
    -- close: no more goods are expected, the budget gets the value back.
    outcome     TEXT NOT NULL DEFAULT 'replace' CHECK (outcome IN ('replace', 'close')),
    currency    TEXT NOT NULL DEFAULT '',
    total       NUMERIC NOT NULL DEFAULT 0,
    -- How much of the receipt's recognised budget spend this return gave back
    -- (set when sent), so returns of one receipt never give back more than it took.
    budget_released NUMERIC NOT NULL DEFAULT 0,
    notes       TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT '',
    approved_by TEXT NOT NULL DEFAULT '',
    approved_at TIMESTAMPTZ,
    sent_by     TEXT NOT NULL DEFAULT '',
    sent_at     TIMESTAMPTZ,
    settled_at  TIMESTAMPTZ,
    cancelled_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS supplier_returns_doc_no_key ON supplier_returns (doc_no) WHERE doc_no IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_supplier_returns_grn ON supplier_returns (grn_id);
CREATE INDEX IF NOT EXISTS idx_supplier_returns_po ON supplier_returns (po_id);
CREATE INDEX IF NOT EXISTS idx_supplier_returns_status ON supplier_returns (status);

CREATE TABLE IF NOT EXISTS supplier_return_lines (
    id          SERIAL PRIMARY KEY,
    return_id   UUID NOT NULL REFERENCES supplier_returns(id) ON DELETE CASCADE,
    grn_line_id INTEGER NOT NULL REFERENCES grn_lines(id) ON DELETE RESTRICT,
    item_id     UUID NOT NULL REFERENCES items(id),
    po_line_id  INTEGER REFERENCES po_lines(id) ON DELETE SET NULL,
    qty         NUMERIC NOT NULL CHECK (qty > 0),
    unit_price  NUMERIC NOT NULL DEFAULT 0,
    reason      TEXT NOT NULL CHECK (reason IN ('damaged', 'wrong_item', 'failed_quality', 'over_delivered', 'expired')),
    notes       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_supplier_return_lines_return ON supplier_return_lines (return_id);
CREATE INDEX IF NOT EXISTS idx_supplier_return_lines_grn_line ON supplier_return_lines (grn_line_id);

-- Quantity of an order line that will not be delivered after all (a return that
-- closes it). The line expects qty - closed_qty.
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS closed_qty NUMERIC NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS claim_notes (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    doc_no      TEXT,
    return_id   UUID NOT NULL REFERENCES supplier_returns(id) ON DELETE RESTRICT,
    invoice_id  UUID NOT NULL REFERENCES invoices(id) ON DELETE RESTRICT,
    vendor_id   UUID NOT NULL REFERENCES vendors(id),
    po_id       UUID REFERENCES purchase_orders(id) ON DELETE SET NULL,
    -- net is what the supplier credits before VAT; amount is the gross credit.
    net_amount  NUMERIC NOT NULL CHECK (net_amount > 0),
    amount      NUMERIC NOT NULL CHECK (amount > 0),
    quantity    NUMERIC NOT NULL DEFAULT 0,
    currency    TEXT NOT NULL DEFAULT '',
    reason      TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS claim_notes_doc_no_key ON claim_notes (doc_no) WHERE doc_no IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_claim_notes_invoice ON claim_notes (invoice_id);
CREATE INDEX IF NOT EXISTS idx_claim_notes_return ON claim_notes (return_id);
CREATE INDEX IF NOT EXISTS idx_claim_notes_po ON claim_notes (po_id);
