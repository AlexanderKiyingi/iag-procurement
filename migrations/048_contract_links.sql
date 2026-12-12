-- 048: Requests linked to contract-management contracts and PM projects.
--
-- A governance requisition imported from contract-management
-- (contracts.requisition.approved) now keeps its Project Management project,
-- and learns the contract it was converted into
-- (contracts.requisition.converted). Once converted, the request is bought
-- against that contract: no RFQ, PO or award can be raised from it here.

ALTER TABLE requisitions
    ADD COLUMN IF NOT EXISTS pm_project_id      text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS cm_contract_id     text,
    ADD COLUMN IF NOT EXISTS cm_contract_number text,
    ADD COLUMN IF NOT EXISTS cm_converted_at    timestamptz;

CREATE INDEX IF NOT EXISTS idx_requisitions_cm_contract
    ON requisitions (cm_contract_id) WHERE cm_contract_id IS NOT NULL;
