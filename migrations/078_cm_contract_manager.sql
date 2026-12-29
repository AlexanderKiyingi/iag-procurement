-- 078: who manages a contract copied from Contract Management.
--
-- The name only, shown on the copy. It is chosen in Contract Management, from
-- HR's staff list, and arrives with contracts.governance_contract.synced.

ALTER TABLE contracts
    ADD COLUMN IF NOT EXISTS cm_manager_name text NOT NULL DEFAULT '';
