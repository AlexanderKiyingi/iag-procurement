-- 044: Fields the procurement frontend's Buyer queue and Payment terms pages
-- need.
--   * requisitions.buyer / next_action / next_action_due: who in procurement is
--     working a requisition and what they do next. Work assignment, not an
--     approval: editable in any status.
--   * purchase_orders.payment_terms / payment_method: agreed terms on the
--     order (set on PATCH, or carried from the RFQ award that raised it).
-- All nullable: NULL means "not set", and reads return it as "".
-- Numbered 044 because the open PRs #11/#12 use 038–043.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS buyer TEXT;

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS next_action TEXT;

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS next_action_due DATE;

ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS payment_terms TEXT;

ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS payment_method TEXT;

CREATE INDEX IF NOT EXISTS idx_requisitions_buyer ON requisitions (buyer) WHERE buyer IS NOT NULL;
