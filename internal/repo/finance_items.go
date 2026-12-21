package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Finance's stock item events (topic iag.finance). Each carries the whole
// item; the key is the item code, so one item's events arrive in order.
const (
	FinanceItemCreated       = "finance.stock_item.created"
	FinanceItemUpdatedEvent  = "finance.stock_item.updated"
	FinanceItemStatusChanged = "finance.stock_item.status_changed"
)

// IsFinanceItemEvent reports whether eventType is one of finance's item events.
func IsFinanceItemEvent(eventType string) bool {
	switch eventType {
	case FinanceItemCreated, FinanceItemUpdatedEvent, FinanceItemStatusChanged:
		return true
	}
	return false
}

// FinanceItem is a finance.stock_item.* payload. Finance owns stock items;
// procurement follows the code (its SKU), name, unit and status and keeps its
// own purchasing fields (last price, preferred vendor, category, stockable,
// attrs) untouched.
type FinanceItem struct {
	ID       uuid.UUID
	Code     string
	Name     string
	UOM      string
	Category string // finance's category code, used only when creating
	Status   string // draft | active | retired
	// Units are the item's alternate units (1 bag = 60 base units). HasUnits
	// is false when the event carried no units key: stored units are then
	// left alone.
	Units    []uom.ItemUnit
	HasUnits bool
}

// ParseFinanceItem reads a finance.stock_item.* payload. An event with no
// valid id or no code is malformed: the caller drops it rather than retrying
// forever.
func ParseFinanceItem(data map[string]any) (FinanceItem, error) {
	str := func(k string) string { s, _ := data[k].(string); return strings.TrimSpace(s) }
	id, err := uuid.Parse(str("id"))
	if err != nil {
		return FinanceItem{}, fmt.Errorf("%w: finance stock item event has no valid id", ErrInvalidArgument)
	}
	fi := FinanceItem{
		ID: id, Code: str("code"), Name: str("name"), UOM: str("uom"),
		Category: str("category_code"), Status: strings.ToLower(str("status")),
	}
	if fi.Units, fi.HasUnits, err = ParseItemUnits(data); err != nil {
		return FinanceItem{}, err
	}
	if fi.Code == "" {
		return FinanceItem{}, fmt.Errorf("%w: finance stock item %s has no code", ErrInvalidArgument, id)
	}
	if fi.Name == "" {
		fi.Name = fi.Code
	}
	return fi, nil
}

// Outcomes of ApplyFinanceItem.
const (
	FinanceItemUpdated   = "updated"   // already linked; identity refreshed
	FinanceItemLinked    = "linked"    // one unlinked item had this SKU; now linked
	FinanceItemNew       = "created"   // no procurement item yet; one created
	FinanceItemWaiting   = "waiting"   // not in use in finance yet (draft/retired) and no item here; nothing to do
	FinanceItemAmbiguous = "ambiguous" // several unlinked items share the SKU
)

// ApplyFinanceItem makes procurement's item list follow one finance item.
//
//  1. An item already linked to it takes its code (as sku), name, uom and
//     status.
//  2. Otherwise exactly one unlinked item with the same SKU (case and spaces
//     ignored) is linked and refreshed: the one-off backfill path.
//  3. Several unlinked items with that SKU: nothing changes, because guessing
//     would point purchase history at the wrong item. They show on
//     ListUnlinkedStockItems for a person to merge or rename.
//  4. No item at all: an active finance item is created here so a buyer can
//     order it; a draft or retired one is not (nothing to buy yet, or any
//     more) and is created when it becomes active.
//
// Category, last price, preferred vendor, currency, stockable and attrs are
// procurement's and are never overwritten. Idempotent: a repeated event
// changes nothing.
func (p *Procurement) ApplyFinanceItem(ctx context.Context, fi FinanceItem) (string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var linkedID string
	err = tx.QueryRow(ctx, `SELECT id::text FROM items WHERE finance_item_id = $1 FOR UPDATE`, fi.ID).Scan(&linkedID)
	switch {
	case err == nil:
		if err := refreshFromFinance(ctx, tx, linkedID, fi); err != nil {
			return "", err
		}
		return FinanceItemUpdated, tx.Commit(ctx)
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}

	rows, err := tx.Query(ctx, `
		SELECT id::text FROM items
		WHERE finance_item_id IS NULL AND lower(btrim(sku)) = lower($1)
		ORDER BY id FOR UPDATE`, fi.Code)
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
		if fi.Status != "active" {
			return FinanceItemWaiting, nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO items (sku, name, category, uom, currency, finance_item_id, finance_status, units)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)`,
			fi.Code, fi.Name, fi.Category, uomOrDefault(fi.UOM), BaseCurrency(), fi.ID, fi.Status, unitsJSON(fi),
		); err != nil {
			return "", err
		}
		return FinanceItemNew, tx.Commit(ctx)
	case 1:
		if err := refreshFromFinance(ctx, tx, matches[0], fi); err != nil {
			return "", err
		}
		return FinanceItemLinked, tx.Commit(ctx)
	default:
		log.Printf("procurement: finance item %s matches %d unlinked items %v; not linked, resolve by hand",
			fi.Code, len(matches), matches)
		return FinanceItemAmbiguous, nil
	}
}

func uomOrDefault(u string) string {
	if u == "" {
		return "ea"
	}
	return u
}

// unitsJSON is the units column value for an item event: its units, or "[]".
func unitsJSON(fi FinanceItem) string {
	if len(fi.Units) == 0 {
		return "[]"
	}
	b, err := json.Marshal(fi.Units)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func refreshFromFinance(ctx context.Context, tx pgx.Tx, id string, fi FinanceItem) error {
	// Finance locks plain unit changes, so a different unit here means a
	// base_unit_changed event was missed. Stock and prices are in the stored
	// unit, so relabelling would misstate them: keep the stored unit.
	// (First linking of a legacy item by SKU still adopts finance's unit: that
	// is how old labels get corrected.)
	var stored string
	var linked bool
	if err := tx.QueryRow(ctx, `SELECT uom, finance_item_id IS NOT NULL FROM items WHERE id::text = $1`, id).Scan(&stored, &linked); err != nil {
		return err
	}
	if linked && fi.UOM != "" && strings.TrimSpace(stored) != "" && !strings.EqualFold(strings.TrimSpace(stored), fi.UOM) {
		log.Printf("procurement: WARNING finance item %s: base unit is %q in finance but %q here; kept — a base_unit_changed event was missed", fi.Code, fi.UOM, stored)
		fi.UOM = ""
		fi.HasUnits = false // its factors are in the new unit
	}
	if fi.HasUnits {
		// Finance sends the whole list, so it replaces what is stored. An
		// event with no units key leaves them alone.
		if _, err := tx.Exec(ctx, `UPDATE items SET units = $2::jsonb WHERE id::text = $1 AND units IS DISTINCT FROM $2::jsonb`,
			id, unitsJSON(fi)); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `
		UPDATE items
		SET finance_item_id = $2, sku = $3, name = $4,
		    uom = CASE WHEN $5 = '' THEN uom ELSE $5 END,
		    finance_status = $6
		WHERE id::text = $1
		  AND (finance_item_id IS DISTINCT FROM $2 OR sku <> $3 OR name <> $4
		       OR ($5 <> '' AND uom <> $5) OR finance_status <> $6)`,
		id, fi.ID, fi.Code, fi.Name, fi.UOM, fi.Status)
	return err
}

// UnlinkedStockItem is a stocked procurement item no finance item has
// claimed: a SKU finance does not know, a typo, or a duplicate.
type UnlinkedStockItem struct {
	ID        string `json:"id"`
	SKU       string `json:"sku"`
	Name      string `json:"name"`
	UOM       string `json:"uom"`
	Category  string `json:"category"`
	Duplicate bool   `json:"duplicateSku"` // another unlinked item has the same SKU
}

// ListUnlinkedStockItems lists stockable items with no finance link, for a
// person to resolve: ask finance for the item, fix the SKU, or merge
// duplicates. Non-stock items (stockable = false) are not expected to link.
func (p *Procurement) ListUnlinkedStockItems(ctx context.Context) ([]UnlinkedStockItem, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id::text, sku, name, uom, category,
		       COUNT(*) OVER (PARTITION BY lower(btrim(sku))) > 1
		FROM items
		WHERE finance_item_id IS NULL AND stockable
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
