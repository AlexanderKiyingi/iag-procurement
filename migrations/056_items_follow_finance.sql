-- 056: procurement items follow finance's stock item master.
--
-- Finance owns every stock item (user decision 2026-12-18): spare parts, raw
-- materials, tools, consumables, products and assets. Procurement keeps its
-- row per item for what only purchasing knows (last price, preferred vendor,
-- category, stockable, attrs) and links it to the finance item by id. Until
-- now items were joined to the rest of the platform by SKU text alone, so a
-- typo or a rename lost the link.
--
-- finance_item_id is set from finance.stock_item.* (by id, or by a single SKU
-- match the first time). Items finance does not hold (services, fees) keep it
-- NULL. finance_status mirrors the finance item's status (draft, active,
-- retired).
--
-- (054 was the warehouse-following version of this, never merged; the
-- number is left unused.) Safe to run twice.
ALTER TABLE items ADD COLUMN IF NOT EXISTS finance_item_id UUID;
ALTER TABLE items ADD COLUMN IF NOT EXISTS finance_status TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS items_finance_item_id_uidx
    ON items (finance_item_id) WHERE finance_item_id IS NOT NULL;
