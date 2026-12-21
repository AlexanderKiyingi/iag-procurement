-- 070: units of measure (plan: docs/planning/UNITS_OF_MEASURE_PLAN.md, phase 4).
--
-- Finance owns each item's base unit and its alternate units (1 bag = 60 kg).
-- Procurement keeps a copy of those units on its item (from the units list in
-- finance.stock_item.* events) and uses it to turn what a buyer types
-- ("10 bag") into the item's base unit.
--
-- From now on, on a line that names an item:
--   qty / unit_price (est_unit_price)  are in the item's BASE unit, so every
--                                       balance, limit, match and report that
--                                       already reads them stays right;
--   entered_qty / entered_uom / uom_factor / entered_unit_price keep what was
--                                       typed and the factor in force.
-- Lines written before this migration have no entered_* values and mean what
-- they always meant (base unit, factor 1).
--
-- Additive and safe to run twice.
ALTER TABLE items ADD COLUMN IF NOT EXISTS units JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE requisition_lines ADD COLUMN IF NOT EXISTS entered_qty NUMERIC;
ALTER TABLE requisition_lines ADD COLUMN IF NOT EXISTS entered_uom TEXT NOT NULL DEFAULT '';
ALTER TABLE requisition_lines ADD COLUMN IF NOT EXISTS uom_factor NUMERIC NOT NULL DEFAULT 1;
ALTER TABLE requisition_lines ADD COLUMN IF NOT EXISTS entered_est_unit_price NUMERIC;

ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS entered_qty NUMERIC;
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS entered_uom TEXT NOT NULL DEFAULT '';
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS uom_factor NUMERIC NOT NULL DEFAULT 1;
ALTER TABLE po_lines ADD COLUMN IF NOT EXISTS entered_unit_price NUMERIC;

ALTER TABLE grn_lines ADD COLUMN IF NOT EXISTS entered_qty NUMERIC;
ALTER TABLE grn_lines ADD COLUMN IF NOT EXISTS entered_uom TEXT NOT NULL DEFAULT '';
ALTER TABLE grn_lines ADD COLUMN IF NOT EXISTS uom_factor NUMERIC NOT NULL DEFAULT 1;
ALTER TABLE grn_lines ADD COLUMN IF NOT EXISTS entered_unit_price NUMERIC;

-- The fuel catalogue (017) is bought in litres; use the catalogue code.
UPDATE items SET uom = 'L'
WHERE sku IN ('FUEL-DIESEL', 'FUEL-PETROL', 'FUEL-KEROSENE') AND lower(uom) = 'litre';
