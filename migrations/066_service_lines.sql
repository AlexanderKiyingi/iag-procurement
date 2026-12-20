-- 066: services on orders and receipts.
--
-- An order line had to be a stock item, so repairs, cleaning, transport and
-- consultancy were ordered as invented items or not through procurement. A
-- line with no item is now a service, named by its description, and receiving
-- one is accepting the work: someone in the department signs it off.
--
-- Safe to run twice.
ALTER TABLE po_lines ALTER COLUMN item_id DROP NOT NULL;
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '';
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS uom TEXT NOT NULL DEFAULT '';
-- The maintenance work order the service is for, as printed on it.
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS work_order_num TEXT NOT NULL DEFAULT '';

ALTER TABLE grn_lines ALTER COLUMN item_id DROP NOT NULL;
ALTER TABLE grn_lines ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'po_lines_item_or_service' AND conrelid = 'po_lines'::regclass) THEN
        ALTER TABLE po_lines ADD CONSTRAINT po_lines_item_or_service CHECK (item_id IS NOT NULL OR btrim(description) <> '');
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'grn_lines_item_or_service' AND conrelid = 'grn_lines'::regclass) THEN
        ALTER TABLE grn_lines ADD CONSTRAINT grn_lines_item_or_service CHECK (item_id IS NOT NULL OR btrim(description) <> '');
    END IF;
END $$;

-- Acceptance of the work on a receipt with service lines.
ALTER TABLE grns ADD COLUMN IF NOT EXISTS service_from DATE;
ALTER TABLE grns ADD COLUMN IF NOT EXISTS service_to DATE;
ALTER TABLE grns ADD COLUMN IF NOT EXISTS accepted_by TEXT NOT NULL DEFAULT '';
ALTER TABLE grns ADD COLUMN IF NOT EXISTS accepted_at TIMESTAMPTZ;
