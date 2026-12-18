-- 054: procurement items follow warehouse's stock-item list.
--
-- Warehouse owns stock items (spare parts, raw materials, tools, consumables;
-- user decision 2026-12-17). Procurement keeps its row per item for what only
-- purchasing knows (last price, preferred vendor, attrs) and links it to the
-- warehouse item by id. Until now the two were joined by SKU text alone, so a
-- typo or a rename lost the link.
--
-- warehouse_item_id is set from warehouse.item.upserted (by id, or by a single
-- SKU match the first time). Items warehouse does not hold — services, fees,
-- fuel — keep it NULL. warehouse_status mirrors the warehouse item's status;
-- warehouse_updated_at drops an older event that arrives after a newer one.
ALTER TABLE items ADD COLUMN IF NOT EXISTS warehouse_item_id UUID;
ALTER TABLE items ADD COLUMN IF NOT EXISTS warehouse_status TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN IF NOT EXISTS warehouse_updated_at TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS items_warehouse_item_id_uidx
    ON items (warehouse_item_id) WHERE warehouse_item_id IS NOT NULL;
