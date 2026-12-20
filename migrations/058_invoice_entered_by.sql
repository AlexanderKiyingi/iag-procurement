-- 058: who entered an invoice, so that person cannot also approve it.
--
-- Filled from the audit trail for invoices already recorded. One whose entry
-- is not there keeps '' and can be approved by anyone allowed to, as before.
-- A supplier's portal invoice has reviewed_by: the buyer who accepted it.
--
-- Safe to run twice.
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS created_by TEXT NOT NULL DEFAULT '';

UPDATE invoices i SET created_by = a.username
FROM (
    SELECT DISTINCT ON (target) target, username FROM audit_entries
    WHERE action = 'create' ORDER BY target, ts, id
) a
WHERE a.target = i.id::text AND i.created_by = '' AND i.submitted_via <> 'portal'
  AND lower(btrim(a.username)) NOT IN ('', 'unknown');
