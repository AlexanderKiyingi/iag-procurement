-- 057: goods-received lines name the purchase-order line they were received on.
--
-- Receipts were matched to the order by item. An order with one item on two
-- lines counted the whole delivery on both, and nothing compared what arrived
-- with what was ordered.
--
-- Safe to run twice.
ALTER TABLE grn_lines ADD COLUMN IF NOT EXISTS po_line_id INTEGER REFERENCES po_lines(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_grn_lines_po_line ON grn_lines (po_line_id) WHERE po_line_id IS NOT NULL;

-- Existing lines, where the order has the item once. The rest stay NULL: which
-- line they were for is not known, and reversing one still goes by item.
UPDATE grn_lines gl SET po_line_id = pl.id
FROM grns g, po_lines pl
WHERE g.id = gl.grn_id AND pl.po_id = g.po_id AND pl.item_id = gl.item_id AND gl.po_line_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM po_lines o WHERE o.po_id = pl.po_id AND o.item_id = pl.item_id AND o.id <> pl.id);

-- Whether this receipt's quantities are in po_lines.received_qty. Until now a
-- receipt that recognised no value was skipped, so reversing it must not
-- subtract anything. Guarded by the column's own creation, so a second run
-- leaves receipts posted since then alone.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns
                   WHERE table_schema = current_schema() AND table_name = 'grns' AND column_name = 'received_qty_applied') THEN
        ALTER TABLE grns ADD COLUMN received_qty_applied BOOLEAN NOT NULL DEFAULT FALSE;
        UPDATE grns SET received_qty_applied = TRUE WHERE budget_recognized AND recognized_amount > 0;
    END IF;
END $$;

-- How far over the ordered quantity this item may be received, in percent.
-- NULL = the company setting (OVER_RECEIPT_TOLERANCE_PCT).
ALTER TABLE items ADD COLUMN IF NOT EXISTS over_receipt_pct NUMERIC
    CHECK (over_receipt_pct IS NULL OR (over_receipt_pct >= 0 AND over_receipt_pct <= 100));
