-- Supplier self-service through the portal (frontend plan decision D3).
--
-- * Order acknowledgement: the supplier accepts an approved order, or
--   declines it with a reason. Buyers see the answer on the order.
-- * Supplier invoices: submitted against the supplier's own order, they wait
--   as "Submitted by Supplier" until a buyer accepts them into the normal
--   flow (three-way match, approval) or rejects them. Finance hears of an
--   invoice only on approval, as before.
-- * Delivery notes: what the supplier shipped against an order, line by line.
--   Storekeepers raise the goods receipt from it; the receipt stays the
--   receiving record and marks the note received.
-- * No-bid quote lines: a supplier may decline single lines of an RFQ.
-- * Portal permissions acknowledge_own_po, submit_own_invoice and
--   submit_own_delivery_note, granted wherever view_own_po is held (as 042).
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE purchase_orders
    ADD COLUMN IF NOT EXISTS ack_status TEXT NOT NULL DEFAULT ''
        CHECK (ack_status IN ('', 'Accepted', 'Declined')),
    ADD COLUMN IF NOT EXISTS ack_note TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS ack_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS ack_by TEXT NOT NULL DEFAULT '';

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS submitted_via TEXT NOT NULL DEFAULT 'buyer'
        CHECK (submitted_via IN ('buyer', 'portal')),
    ADD COLUMN IF NOT EXISTS supplier_note TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS review_note TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS reviewed_by TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS reviewed_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_invoices_supplier_submitted
    ON invoices (vendor_id) WHERE status = 'Submitted by Supplier';

CREATE TABLE IF NOT EXISTS delivery_notes (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    doc_no      TEXT NOT NULL,
    vendor_id   UUID NOT NULL REFERENCES vendors (id),
    po_id       UUID NOT NULL REFERENCES purchase_orders (id) ON DELETE CASCADE,
    supplier_ref TEXT NOT NULL DEFAULT '',
    ship_date   DATE NOT NULL,
    carrier     TEXT NOT NULL DEFAULT '',
    tracking    TEXT NOT NULL DEFAULT '',
    notes       TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'Submitted'
        CHECK (status IN ('Submitted', 'Received', 'Withdrawn')),
    grn_id      UUID REFERENCES grns (id) ON DELETE SET NULL,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_delivery_notes_po ON delivery_notes (po_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_delivery_notes_vendor ON delivery_notes (vendor_id, created_at DESC);

CREATE TABLE IF NOT EXISTS delivery_note_lines (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    delivery_note_id UUID NOT NULL REFERENCES delivery_notes (id) ON DELETE CASCADE,
    line_no          INTEGER NOT NULL,
    item_id          UUID NOT NULL REFERENCES items (id),
    qty              NUMERIC NOT NULL CHECK (qty > 0),
    UNIQUE (delivery_note_id, line_no)
);

ALTER TABLE rfq_quote_lines
    ADD COLUMN IF NOT EXISTS no_bid BOOLEAN NOT NULL DEFAULT FALSE;

INSERT INTO auth_permissions (code, name, description) VALUES
    ('procurement.acknowledge_own_po', 'Can acknowledge own purchase orders', 'Accept or decline the vendor''s own purchase orders (supplier portal)'),
    ('procurement.submit_own_invoice', 'Can submit own invoices', 'Submit invoices against the vendor''s own purchase orders (supplier portal)'),
    ('procurement.submit_own_delivery_note', 'Can submit own delivery notes', 'Submit delivery notes against the vendor''s own purchase orders (supplier portal)')
ON CONFLICT (code) DO NOTHING;

INSERT INTO auth_group_permissions (group_id, permission_id)
SELECT DISTINCT gp.group_id, np.id
FROM auth_group_permissions gp
JOIN auth_permissions tp ON tp.id = gp.permission_id AND tp.code = 'procurement.view_own_po'
JOIN auth_permissions np ON np.code IN ('procurement.acknowledge_own_po', 'procurement.submit_own_invoice', 'procurement.submit_own_delivery_note')
ON CONFLICT (group_id, permission_id) DO NOTHING;
