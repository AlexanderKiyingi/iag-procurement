-- 063: supplier compliance (plan 4.1).
--
-- Tax fields on the supplier, the documents each supplier category must keep
-- on file, the documents themselves, and a small settings table for the
-- supplier rules (warn or block, how early to warn, and later the supplier
-- emails and reminders).
--
-- Nothing here refuses anything by itself: the check is "warn" until someone
-- sets compliance_mode to "block". Safe to run twice.
ALTER TABLE vendors ADD COLUMN IF NOT EXISTS legal_name TEXT NOT NULL DEFAULT '';

ALTER TABLE vendors ADD COLUMN IF NOT EXISTS tin TEXT NOT NULL DEFAULT '';

ALTER TABLE vendors ADD COLUMN IF NOT EXISTS vat_registered BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE vendors ADD COLUMN IF NOT EXISTS withholding_exempt BOOLEAN NOT NULL DEFAULT false;

-- One supplier per tax number, ignoring spaces and case. Blank is not a number.
CREATE UNIQUE INDEX IF NOT EXISTS vendors_tin_unique
    ON vendors (upper(regexp_replace(tin, '\s', '', 'g')))
    WHERE tin <> '';

CREATE TABLE IF NOT EXISTS supplier_settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- category '' means every supplier.
CREATE TABLE IF NOT EXISTS supplier_document_requirements (
    id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    category TEXT NOT NULL DEFAULT '',
    doc_type TEXT NOT NULL,
    UNIQUE (category, doc_type)
);

CREATE TABLE IF NOT EXISTS supplier_documents (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    vendor_id  UUID NOT NULL REFERENCES vendors (id) ON DELETE CASCADE,
    doc_type   TEXT NOT NULL,
    number     TEXT NOT NULL DEFAULT '',
    issued_on  DATE,
    expires_on DATE,
    -- The id of the file in the shared attachments table, once uploaded.
    file_ref   TEXT NOT NULL DEFAULT '',
    checked_by TEXT NOT NULL DEFAULT '',
    checked_at TIMESTAMPTZ,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS supplier_documents_vendor_idx ON supplier_documents (vendor_id, doc_type);
