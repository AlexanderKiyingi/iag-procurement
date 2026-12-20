-- 059: the supplier's EFRIS fiscal document number on an invoice.
--
-- A VAT invoice from a registered supplier carries the number URA issued for
-- it. Finance keeps it on the payable so input VAT can be supported.
--
-- Safe to run twice.
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS efris_number TEXT NOT NULL DEFAULT '';
