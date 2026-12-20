-- 061: agreed prices and limits on supplier contracts (plan 3.1).
--
--   * contract_lines: what a contract agreed, per item: unit price, an optional
--     most-that-may-be-ordered quantity and optional dates. A contract with no
--     lines agrees no prices, and an order against it is unaffected.
--   * purchase_orders.contract_override_*: the written reason, and who gave it,
--     when an order went past a contract's price or value with the override
--     permission.
--   * contract_reminders: one row per "contract X ends on D, told at N days".
--     The primary key is what keeps a reminder from repeating on every run, or
--     from being sent twice by two copies of the service.
--
-- Safe to run twice. Statements are separated by blank lines because the
-- migrator splits on ";\n\n".

CREATE TABLE IF NOT EXISTS contract_lines (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    contract_id UUID NOT NULL REFERENCES contracts (id) ON DELETE CASCADE,
    item_id UUID REFERENCES items (id) ON DELETE RESTRICT,
    description TEXT NOT NULL DEFAULT '',
    unit TEXT NOT NULL DEFAULT '',
    unit_price NUMERIC NOT NULL CHECK (unit_price >= 0),
    max_qty NUMERIC CHECK (max_qty IS NULL OR max_qty > 0),
    valid_from DATE,
    valid_to DATE,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (item_id IS NOT NULL OR description <> ''),
    CHECK (valid_from IS NULL OR valid_to IS NULL OR valid_from <= valid_to)
);

CREATE INDEX IF NOT EXISTS idx_contract_lines_contract ON contract_lines (contract_id);

CREATE INDEX IF NOT EXISTS idx_contract_lines_item ON contract_lines (item_id) WHERE item_id IS NOT NULL;

ALTER TABLE purchase_orders
    ADD COLUMN IF NOT EXISTS contract_override_reason TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS contract_override_by TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS contract_reminders (
    contract_id UUID NOT NULL REFERENCES contracts (id) ON DELETE CASCADE,
    end_date DATE NOT NULL,
    days_before INTEGER NOT NULL,
    sent_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (contract_id, end_date, days_before)
);
