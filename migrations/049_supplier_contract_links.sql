-- 049: Supplier contracts ↔ purchase orders ↔ contract-management contracts.
--
-- Procurement keeps its own supplier contracts (price/term agreements);
-- contract-management keeps governed project contracts. They stay two kinds of
-- contract, linked rather than merged:
--   contracts.cm_contract_id / cm_contract_number  the CM contract a supplier
--                                                  agreement sits under
--   purchase_orders.contract_id                    the supplier contract a PO
--                                                  is ordered against (checked:
--                                                  same supplier and currency,
--                                                  live, inside its term)
--   purchase_orders.cm_contract_id                 a CM contract named on the
--                                                  PO directly; otherwise the
--                                                  PO reads its supplier
--                                                  contract's
-- Deleting a supplier contract unlinks its POs rather than failing.

ALTER TABLE contracts
    ADD COLUMN IF NOT EXISTS cm_contract_id     text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS cm_contract_number text NOT NULL DEFAULT '';

ALTER TABLE purchase_orders
    ADD COLUMN IF NOT EXISTS contract_id    uuid REFERENCES contracts(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS cm_contract_id text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_purchase_orders_contract ON purchase_orders (contract_id) WHERE contract_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_contracts_cm_contract ON contracts (cm_contract_id) WHERE cm_contract_id <> '';
