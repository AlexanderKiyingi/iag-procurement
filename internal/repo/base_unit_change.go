package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/jackc/pgx/v5"
)

// FinanceBaseUnitChanged is finance's "change base unit" event. It rescales; it
// is not a plain item update, so the consumer routes it before the others.
const FinanceBaseUnitChanged = "finance.stock_item.base_unit_changed"

// BaseUnitChange is a finance.stock_item.base_unit_changed payload.
type BaseUnitChange struct {
	Item      FinanceItem // the new base unit and the new alternate units
	ChangeID  string
	OldUOM    string
	NewUOM    string
	OldPerNew float64 // old base units in one new one: prices × this
	QtyFactor float64 // 1 / OldPerNew: quantities × this
	ChangedAt string
	ChangedBy string
	Reason    string
}

// ParseBaseUnitChange reads the payload. The item must parse like any finance
// item, and the change needs an id, both units and a factor above zero (either
// of old_per_new and qty_factor is enough).
func ParseBaseUnitChange(data map[string]any) (BaseUnitChange, error) {
	fi, err := ParseFinanceItem(data)
	if err != nil {
		return BaseUnitChange{}, err
	}
	str := func(k string) string { s, _ := data[k].(string); return strings.TrimSpace(s) }
	c := BaseUnitChange{Item: fi, ChangeID: str("change_id"), OldUOM: str("old_uom"), NewUOM: str("new_uom"),
		ChangedAt: str("changed_at"), ChangedBy: str("changed_by"), Reason: str("reason")}
	c.OldPerNew, _ = data["old_per_new"].(float64)
	c.QtyFactor, _ = data["qty_factor"].(float64)
	if c.QtyFactor <= 0 && c.OldPerNew > 0 {
		c.QtyFactor = 1 / c.OldPerNew
	}
	if c.OldPerNew <= 0 && c.QtyFactor > 0 {
		c.OldPerNew = 1 / c.QtyFactor
	}
	if c.NewUOM == "" {
		c.NewUOM = fi.UOM
	}
	if c.ChangeID == "" || c.OldUOM == "" || c.NewUOM == "" || c.OldPerNew <= 0 || c.QtyFactor <= 0 {
		return BaseUnitChange{}, fmt.Errorf("%w: base unit change %q is incomplete", ErrInvalidArgument, c.ChangeID)
	}
	return c, nil
}

// Outcomes of ApplyBaseUnitChange.
const (
	BaseUnitApplied   = "applied"
	BaseUnitReplayed  = "replayed"      // this change_id was applied before
	BaseUnitIgnored   = "ignored"       // no procurement item for it
	BaseUnitNoRescale = "unit_mismatch" // item not in the old unit: recorded, nothing rescaled
)

// openRequisition and openPO say which documents still move: a requisition not
// yet turned into an order or closed, and an order not cancelled or closed.
const (
	openRequisition = `lower(status) NOT IN ('ordered', 'received', 'partially received', 'closed', 'rejected', 'cancelled', 'withdrawn', 'fulfilled')`
	openPO          = `lower(status) NOT IN ('closed', 'cancelled', 'rejected', 'received')`
)

// ApplyBaseUnitChange follows finance's base unit change for one item, in one
// transaction (units of measure plan §5). With qty_factor = 1/old_per_new:
//
//   - the item: stock, reorder × qty_factor; last_price × old_per_new; uom =
//     new unit; units = finance's list (or each local factor ÷ old_per_new when
//     the event has none);
//   - open requisition lines and open PO lines (not fully received or closed):
//     qty (and a PO line's received and closed qty) × qty_factor; price per base
//     unit × old_per_new; entered qty, unit and price stay as typed and
//     uom_factor becomes old × qty_factor, so entered × factor is still the base
//     quantity. A line with nothing entered yet is given its old figures as
//     entered, so what was typed is not lost;
//   - GRN lines, receipts, invoices and every closed line are history and are
//     not touched.
//
// Money is NUMERIC without scale here, so nothing is rounded beyond float
// precision of the factor. An unknown item is ignored; a change_id seen before
// is a no-op; an item not in old_uom is recorded but not rescaled.
func (p *Procurement) ApplyBaseUnitChange(ctx context.Context, ch BaseUnitChange) (string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var itemID, curUOM string
	var rawUnits []byte
	err = tx.QueryRow(ctx, `SELECT id::text, uom, units FROM items WHERE finance_item_id = $1 FOR UPDATE`, ch.Item.ID).Scan(&itemID, &curUOM, &rawUnits)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `
			SELECT id::text, uom, units FROM items
			WHERE finance_item_id IS NULL AND lower(btrim(sku)) = lower($1) FOR UPDATE`, ch.Item.Code).Scan(&itemID, &curUOM, &rawUnits)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		log.Printf("procurement: base unit change %s: no item for finance item %s; ignored", ch.ChangeID, ch.Item.Code)
		return BaseUnitIgnored, nil
	}
	if err != nil {
		return "", err
	}

	outcome := BaseUnitApplied
	rescale := strings.EqualFold(strings.TrimSpace(curUOM), ch.OldUOM)
	if !rescale {
		outcome = BaseUnitNoRescale
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO base_unit_changes (change_id, item_id, old_uom, new_uom, old_per_new, qty_factor, outcome, reason, changed_by, changed_at)
		VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, '')::timestamptz)
		ON CONFLICT (change_id) DO NOTHING`,
		ch.ChangeID, itemID, ch.OldUOM, ch.NewUOM, ch.OldPerNew, ch.QtyFactor, outcome, ch.Reason, ch.ChangedBy, ch.ChangedAt)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return BaseUnitReplayed, nil
	}
	if !rescale {
		log.Printf("procurement: WARNING base unit change %s: item %s is in %q here, not %q; nothing rescaled", ch.ChangeID, ch.Item.Code, curUOM, ch.OldUOM)
	}

	qf, pn := ch.QtyFactor, ch.OldPerNew
	if rescale {
		// Units: finance's new list, else the local ones rescaled.
		unitsJSON := ""
		if ch.Item.HasUnits {
			unitsJSON = unitsJSONFor(ch.Item.Units)
		} else {
			var units []uom.ItemUnit
			if len(rawUnits) > 0 {
				_ = json.Unmarshal(rawUnits, &units)
			}
			kept := []uom.ItemUnit{}
			for _, u := range units {
				if strings.EqualFold(u.Code, ch.NewUOM) {
					continue
				}
				u.Factor = u.Factor / pn
				kept = append(kept, u)
			}
			unitsJSON = unitsJSONFor(kept)
		}
		steps := []struct {
			sql  string
			args []any
		}{
			{`UPDATE items SET uom = $2, stock = stock * $3::numeric, reorder = reorder * $3::numeric,
				last_price = last_price * $4::numeric, units = $5::jsonb, finance_item_id = $6 WHERE id = $1::uuid`,
				[]any{itemID, ch.NewUOM, qf, pn, unitsJSON, ch.Item.ID}},
			{`UPDATE requisition_lines SET
				entered_qty = COALESCE(entered_qty, qty),
				entered_uom = COALESCE(NULLIF(entered_uom, ''), $2),
				entered_est_unit_price = COALESCE(entered_est_unit_price, est_unit_price),
				uom_factor = uom_factor * $3::numeric,
				qty = qty * $3::numeric, est_unit_price = est_unit_price * $4::numeric,
				uom = CASE WHEN lower(uom) = lower($2) THEN $5 ELSE uom END
				WHERE item_id = $1::uuid AND requisition_id IN (SELECT id FROM requisitions WHERE ` + openRequisition + `)`,
				[]any{itemID, ch.OldUOM, qf, pn, ch.NewUOM}},
			{`UPDATE po_lines SET
				entered_qty = COALESCE(entered_qty, qty),
				entered_uom = COALESCE(NULLIF(entered_uom, ''), $2),
				entered_unit_price = COALESCE(entered_unit_price, unit_price),
				uom_factor = uom_factor * $3::numeric,
				qty = qty * $3::numeric, received_qty = received_qty * $3::numeric, closed_qty = closed_qty * $3::numeric,
				unit_price = unit_price * $4::numeric,
				uom = CASE WHEN lower(uom) = lower($2) THEN $5 ELSE uom END
				WHERE item_id = $1::uuid AND received_qty + closed_qty < qty
				AND po_id IN (SELECT id FROM purchase_orders WHERE ` + openPO + `)`,
				[]any{itemID, ch.OldUOM, qf, pn, ch.NewUOM}},
		}
		for _, st := range steps {
			if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
				return "", fmt.Errorf("base unit change: %w", err)
			}
		}
	} else if ch.Item.HasUnits {
		if _, err := tx.Exec(ctx, `UPDATE items SET units = $2::jsonb WHERE id = $1::uuid`, itemID, unitsJSONFor(ch.Item.Units)); err != nil {
			return "", err
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ('iag-finance', 'finance.stock_item.base_unit_changed', $1, $2)`,
		ch.Item.Code, fmt.Sprintf("Base unit %s -> %s (1 new = %v old), change %s, %s; outcome %s",
			ch.OldUOM, ch.NewUOM, ch.OldPerNew, ch.ChangeID, ch.Reason, outcome)); err != nil {
		return "", err
	}
	return outcome, tx.Commit(ctx)
}

func unitsJSONFor(units []uom.ItemUnit) string {
	if len(units) == 0 {
		return "[]"
	}
	b, err := json.Marshal(units)
	if err != nil {
		return "[]"
	}
	return string(b)
}
