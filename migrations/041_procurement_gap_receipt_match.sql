-- 041: procurement gap remediation, phase 3 (receipt, match, invoice, payment).
--   * invoices.quantity / vat_amount / tax_code are what finance reads off
--     procurement.invoice.received (quantity for its qty match, VAT for the
--     input-VAT split). amount stays the gross invoice value; the three-way
--     match compares amount - vat_amount with the received value.
--   * invoices.received_value / invoiced_to_date / vendor_mismatch /
--     currency_mismatch are the inputs of the last three-way match, kept so the
--     UI can show why an invoice is or is not matched.
--   * invoices.approved_at / approved_by record the approval that sent the
--     invoice to finance (decision D5); an approved invoice is locked.
--   * contracts.notes: the contract form has always sent notes, and they were
--     dropped.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS quantity NUMERIC,
    ADD COLUMN IF NOT EXISTS vat_amount NUMERIC NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS tax_code TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS received_value NUMERIC NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS invoiced_to_date NUMERIC NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS vendor_mismatch BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS currency_mismatch BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS approved_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS approved_by TEXT NOT NULL DEFAULT '';

ALTER TABLE contracts ADD COLUMN IF NOT EXISTS notes TEXT NOT NULL DEFAULT '';
