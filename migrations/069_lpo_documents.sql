-- 069: the purchase order document (LPO) made and kept by the service.
--
-- 1. Where an order is delivered, and whom to ask for there.
-- 2. A copy of every order as it was issued. It is written in the transaction
--    that approves the order and never changed, so a supplier renamed later, or
--    new company details, do not alter an order that is already out.
-- 3. The approver's name as it was when they signed (sign-in gives an email,
--    which is not printed).
-- 4. Supplier emails can name the issued copy they carry.
--
-- Safe to run twice.
ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS delivery_address TEXT NOT NULL DEFAULT '';
ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS delivery_contact TEXT NOT NULL DEFAULT '';
ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS delivery_phone   TEXT NOT NULL DEFAULT '';

ALTER TABLE purchase_order_approvals ADD COLUMN IF NOT EXISTS actor_name TEXT NOT NULL DEFAULT '';

-- No foreign key: a copy that went to a supplier outlives the order's row.
CREATE TABLE IF NOT EXISTS purchase_order_issues (
    id         BIGSERIAL PRIMARY KEY,
    po_id      UUID NOT NULL,
    revision   INT NOT NULL CHECK (revision > 0),
    vendor_id  UUID NOT NULL,
    document   JSONB NOT NULL,
    issued_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    issued_by  TEXT NOT NULL DEFAULT '',
    UNIQUE (po_id, revision)
);

-- The logo is kept once, not inside every issued copy.
CREATE TABLE IF NOT EXISTS lpo_logos (
    hash       TEXT PRIMARY KEY,
    mime       TEXT NOT NULL,
    image      BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE supplier_messages ADD COLUMN IF NOT EXISTS issue_id BIGINT;
