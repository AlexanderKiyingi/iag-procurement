-- Requisition line items (frontend plan decision D1). A requisition may list
-- what it asks for, line by line; an RFQ raised from it with no lines of its
-- own copies them. Optional: a requisition without lines keeps its single
-- estimated total, as before.

CREATE TABLE IF NOT EXISTS requisition_lines (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    requisition_id UUID NOT NULL REFERENCES requisitions (id) ON DELETE CASCADE,
    line_no        INTEGER NOT NULL,
    item_id        UUID REFERENCES items (id),
    description    TEXT NOT NULL,
    qty            NUMERIC NOT NULL CHECK (qty > 0),
    uom            TEXT NOT NULL DEFAULT '',
    est_unit_price NUMERIC NOT NULL DEFAULT 0 CHECK (est_unit_price >= 0),
    UNIQUE (requisition_id, line_no)
);

CREATE INDEX IF NOT EXISTS idx_requisition_lines_item ON requisition_lines (item_id) WHERE item_id IS NOT NULL;
