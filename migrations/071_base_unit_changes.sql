-- 071: base unit changes followed from Finance (units of measure plan, §5).
--
-- finance.stock_item.base_unit_changed carries a change_id. Procurement rescales
-- the item and its open requisition and PO lines in one transaction and records
-- the change here; the primary key makes a replay a no-op. Additive only.
CREATE TABLE IF NOT EXISTS base_unit_changes (
    change_id    TEXT PRIMARY KEY,
    item_id      UUID NOT NULL REFERENCES items(id),
    old_uom      TEXT NOT NULL,
    new_uom      TEXT NOT NULL,
    old_per_new  NUMERIC NOT NULL,
    qty_factor   NUMERIC NOT NULL,
    outcome      TEXT NOT NULL DEFAULT 'applied',
    reason       TEXT NOT NULL DEFAULT '',
    changed_by   TEXT NOT NULL DEFAULT '',
    changed_at   TIMESTAMPTZ,
    applied_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS base_unit_changes_item_idx ON base_unit_changes (item_id, applied_at DESC);
