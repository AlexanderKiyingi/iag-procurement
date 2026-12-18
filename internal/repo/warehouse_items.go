package repo

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WarehouseItem is a warehouse.item.upserted payload: the whole stock item as
// warehouse holds it. Warehouse owns stock items (spare parts, raw materials,
// tools, consumables); procurement follows its identity (sku, name, uom) and
// keeps its own purchasing fields (last price, preferred vendor, category,
// attrs) untouched.
type WarehouseItem struct {
	ItemID       uuid.UUID
	SKU          string
	Name         string
	UOM          string
	CategoryName string
	Status       string
	UpdatedAt    time.Time // zero when the event carries none
}

// ParseWarehouseItem reads a warehouse.item.upserted payload. An event with no
// valid item id or no SKU is malformed: the caller drops it rather than
// retrying forever.
func ParseWarehouseItem(data map[string]any) (WarehouseItem, error) {
	str := func(k string) string { s, _ := data[k].(string); return strings.TrimSpace(s) }
	id, err := uuid.Parse(str("item_id"))
	if err != nil {
		return WarehouseItem{}, fmt.Errorf("%w: warehouse item event has no valid item_id", ErrInvalidArgument)
	}
	wi := WarehouseItem{
		ItemID: id, SKU: str("sku"), Name: str("name"), UOM: str("uom"),
		CategoryName: str("category_name"), Status: str("status"),
	}
	if wi.SKU == "" {
		return WarehouseItem{}, fmt.Errorf("%w: warehouse item %s has no sku", ErrInvalidArgument, id)
	}
	if wi.Name == "" {
		wi.Name = wi.SKU
	}
	if ts := str("updated_at"); ts != "" {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			wi.UpdatedAt = t
		}
	}
	return wi, nil
}

// Outcomes of ApplyWarehouseItem.
const (
	WarehouseItemUpdated   = "updated"   // already linked; identity refreshed
	WarehouseItemLinked    = "linked"    // one unlinked item had this SKU; now linked
	WarehouseItemCreated   = "created"   // no procurement item yet; one created
	WarehouseItemStale     = "stale"     // older than what is already applied
	WarehouseItemAmbiguous = "ambiguous" // several unlinked items share the SKU
)

// ApplyWarehouseItem makes procurement's item list follow one warehouse item.
//
//  1. An item already linked to it takes its sku, name, uom and status.
//  2. Otherwise exactly one unlinked item with the same SKU (case and spaces
//     ignored) is linked and refreshed. That is the one-off backfill path.
//  3. Several unlinked items with that SKU: nothing is changed, because
//     guessing would point purchase history at the wrong item. They show on
//     ListUnlinkedStockItems for a person to merge or rename.
//  4. No item at all: one is created, so a buyer can order it.
//
// Category, last price, preferred vendor, currency, stockable and attrs are
// procurement's and are never overwritten. Idempotent: a repeated or older
// event changes nothing.
func (p *Procurement) ApplyWarehouseItem(ctx context.Context, wi WarehouseItem) (string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var updatedAt *time.Time
	var updatedAtArg any
	if !wi.UpdatedAt.IsZero() {
		updatedAtArg = wi.UpdatedAt
	}

	var linkedID string
	err = tx.QueryRow(ctx, `
		SELECT id::text, warehouse_updated_at FROM items
		WHERE warehouse_item_id = $1 FOR UPDATE`, wi.ItemID,
	).Scan(&linkedID, &updatedAt)
	switch {
	case err == nil:
		if updatedAt != nil && !wi.UpdatedAt.IsZero() && wi.UpdatedAt.Before(*updatedAt) {
			return WarehouseItemStale, nil
		}
		if err := refreshFromWarehouse(ctx, tx, linkedID, wi, updatedAtArg); err != nil {
			return "", err
		}
		return WarehouseItemUpdated, tx.Commit(ctx)
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}

	rows, err := tx.Query(ctx, `
		SELECT id::text FROM items
		WHERE warehouse_item_id IS NULL AND lower(btrim(sku)) = lower($1)
		ORDER BY id FOR UPDATE`, wi.SKU)
	if err != nil {
		return "", err
	}
	var matches []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return "", err
		}
		matches = append(matches, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}

	switch len(matches) {
	case 0:
		if _, err := tx.Exec(ctx, `
			INSERT INTO items (sku, name, category, uom, currency, warehouse_item_id, warehouse_status, warehouse_updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			wi.SKU, wi.Name, wi.CategoryName, wi.UOM, BaseCurrency(), wi.ItemID, wi.Status, updatedAtArg,
		); err != nil {
			return "", err
		}
		return WarehouseItemCreated, tx.Commit(ctx)
	case 1:
		if err := refreshFromWarehouse(ctx, tx, matches[0], wi, updatedAtArg); err != nil {
			return "", err
		}
		return WarehouseItemLinked, tx.Commit(ctx)
	default:
		log.Printf("procurement: warehouse item %s (sku %s) matches %d unlinked items %v; not linked, resolve by hand",
			wi.ItemID, wi.SKU, len(matches), matches)
		return WarehouseItemAmbiguous, nil
	}
}

func refreshFromWarehouse(ctx context.Context, tx pgx.Tx, id string, wi WarehouseItem, updatedAt any) error {
	_, err := tx.Exec(ctx, `
		UPDATE items
		SET warehouse_item_id = $2, sku = $3, name = $4,
		    uom = CASE WHEN $5 = '' THEN uom ELSE $5 END,
		    warehouse_status = $6,
		    warehouse_updated_at = COALESCE($7, warehouse_updated_at)
		WHERE id::text = $1`,
		id, wi.ItemID, wi.SKU, wi.Name, wi.UOM, wi.Status, updatedAt)
	return err
}

// UnlinkedStockItem is a stocked procurement item no warehouse item has
// claimed: a SKU warehouse does not know, a typo, or a duplicate.
type UnlinkedStockItem struct {
	ID        string `json:"id"`
	SKU       string `json:"sku"`
	Name      string `json:"name"`
	UOM       string `json:"uom"`
	Category  string `json:"category"`
	Duplicate bool   `json:"duplicateSku"` // another unlinked item has the same SKU
}

// ListUnlinkedStockItems lists stockable items with no warehouse link, for the
// stores desk to resolve: create the item in warehouse, fix the SKU, or merge
// duplicates. Non-stock items (stockable = false) are not expected to link.
func (p *Procurement) ListUnlinkedStockItems(ctx context.Context) ([]UnlinkedStockItem, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id::text, sku, name, uom, category,
		       COUNT(*) OVER (PARTITION BY lower(btrim(sku))) > 1
		FROM items
		WHERE warehouse_item_id IS NULL AND stockable
		ORDER BY lower(btrim(sku)), id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UnlinkedStockItem{}
	for rows.Next() {
		var it UnlinkedStockItem
		if err := rows.Scan(&it.ID, &it.SKU, &it.Name, &it.UOM, &it.Category, &it.Duplicate); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
