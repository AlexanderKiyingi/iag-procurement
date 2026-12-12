-- 038: procurement gap remediation, phase 0 (stop silent data loss).
--   * invoices.amount_paid accumulates finance.payment.made settlements, so an
--     invoice reads "Part paid" until the cumulative amount covers it instead of
--     "Paid" on the first instalment.
--   * requisitions.pm_kind records which upstream id space pm_requisition_id
--     belongs to (PM cash request, PM material request, governance requisition),
--     so the approval outcome goes out as the event that upstream actually reads.
--   * rfq_quotes.doc_no gives quotes a human-facing number like every other
--     document.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE invoices ADD COLUMN IF NOT EXISTS amount_paid NUMERIC NOT NULL DEFAULT 0;

-- Invoices already marked Paid were settled in full; others carry whatever
-- payments were recorded against them.
UPDATE invoices i
SET amount_paid = CASE
        WHEN lower(i.status) = 'paid' THEN i.amount
        ELSE COALESCE((SELECT SUM(p.amount) FROM payments p WHERE p.invoice_id = i.id), 0)
    END
WHERE i.amount_paid = 0;

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS pm_kind TEXT NOT NULL DEFAULT '';

-- A numeric PM id is a cash request; no workspace owner means a governance
-- import; anything else is a PM material request ("PR-…").
UPDATE requisitions
SET pm_kind = CASE
        WHEN pm_requisition_id ~ '^[0-9]+$' THEN 'cash'
        WHEN pm_workspace_owner IS NULL OR btrim(pm_workspace_owner) = '' THEN 'governance'
        ELSE 'purchase'
    END
WHERE pm_requisition_id IS NOT NULL AND pm_kind = '';

ALTER TABLE rfq_quotes ADD COLUMN IF NOT EXISTS doc_no TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS rfq_quotes_doc_no_key
    ON rfq_quotes (doc_no) WHERE doc_no IS NOT NULL;
