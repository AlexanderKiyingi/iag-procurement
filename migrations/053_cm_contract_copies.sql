-- 053: Contract Management's contracts listed in procurement.
--
-- Procurement keeps a copy of every governance contract in Contract
-- Management, fed by contracts.governance_contract.synced/removed. A copy is a
-- row in contracts with source = 'contract-management', keyed on
-- cm_contract_id. Contract Management owns its title, dates, value, currency
-- and status: procurement shows them and cannot change them.
--
-- The supplier is found through the contractor's supplier party
-- (vendors.party_id), or a unique name match. A contract whose contractor
-- matches no supplier is still listed, with no vendor, and cannot take orders
-- until procurement picks the supplier; hence vendor_id becomes nullable.

ALTER TABLE contracts ALTER COLUMN vendor_id DROP NOT NULL;

ALTER TABLE contracts
    ADD COLUMN IF NOT EXISTS source        text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS cm_contractor text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS cm_party_id   text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS cm_updated_at timestamptz;

CREATE UNIQUE INDEX IF NOT EXISTS uq_contracts_cm_copy
    ON contracts (cm_contract_id) WHERE source = 'contract-management';
