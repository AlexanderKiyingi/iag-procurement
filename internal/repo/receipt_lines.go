package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// SetOverReceiptTolerance sets how far over the ordered quantity goods may be
// received, in percent (see config.OverReceiptPct). An item's own percentage
// wins.
func (p *Procurement) SetOverReceiptTolerance(pct float64) { p.overReceiptPct = max(pct, 0) }

// poLineLimitSQL is the most that may be received on an order line (pl) of an
// item (i) in all; $2 is the company percentage. Work is never accepted beyond
// what was ordered. A return that closes part of a line takes that part out of
// what is expected.
const poLineLimitSQL = `(pl.qty - pl.closed_qty) * (1 + CASE WHEN pl.item_id IS NULL THEN 0 ELSE COALESCE(i.over_receipt_pct, $2::numeric) END / 100)`

// poReceiptLine is an order line as a receipt sees it.
type poReceiptLine struct {
	id                              int
	item, name                      string
	ordered, received, price, limit decimal.Decimal
}

func (l poReceiptLine) open() decimal.Decimal { return l.ordered.Sub(l.received) }

func (p *Procurement) poReceiptLines(ctx context.Context, tx pgx.Tx, poID string) ([]poReceiptLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT pl.id, COALESCE(pl.item_id::text, ''), COALESCE(i.name, pl.description), pl.qty - pl.closed_qty, pl.received_qty, pl.unit_price,
		       `+poLineLimitSQL+`
		FROM po_lines pl LEFT JOIN items i ON i.id = pl.item_id
		WHERE pl.po_id = $1 ORDER BY pl.id`, poID, decimal.NewFromFloat(p.overReceiptPct))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []poReceiptLine
	for rows.Next() {
		var l poReceiptLine
		if err := rows.Scan(&l.id, &l.item, &l.name, &l.ordered, &l.received, &l.price, &l.limit); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// assertGrnSupplier refuses a receipt from a supplier other than the order's.
func assertGrnSupplier(ctx context.Context, tx pgx.Tx, poID, vendorID string) error {
	var same bool
	err := tx.QueryRow(ctx, `SELECT vendor_id::text = lower($2) FROM purchase_orders WHERE id::text = lower($1)`,
		strings.TrimSpace(poID), strings.TrimSpace(vendorID)).Scan(&same)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && !same {
		return fmt.Errorf("%w: this purchase order is with another supplier", ErrInvalidArgument)
	}
	return err
}

// settleGrnLines ties a receipt's lines to the order's lines and prices them
// from the order. With posting set it also requires every line to name one
// order line and refuses quantities over the limit; the caller holds the
// order's row lock, so two receipts posted together are counted one after the
// other. Posting a receipt with no lines receives everything still open.
//
// wholeOrder reports a receipt with no lines of its own: it recognises the
// order's whole open value. An order that itself has no lines is the same.
func (p *Procurement) settleGrnLines(ctx context.Context, tx pgx.Tx, grnID, poID string, posting bool) (wholeOrder bool, err error) {
	order, err := p.poReceiptLines(ctx, tx, poID)
	if err != nil {
		return false, err
	}
	type line struct {
		id, poLine int
		item, name string
		qty        decimal.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT gl.id, COALESCE(gl.po_line_id, 0), COALESCE(gl.item_id::text, ''), COALESCE(i.name, gl.description), gl.qty
		FROM grn_lines gl LEFT JOIN items i ON i.id = gl.item_id WHERE gl.grn_id = $1 ORDER BY gl.id`, grnID)
	if err != nil {
		return false, err
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l line, err error) {
		err = r.Scan(&l.id, &l.poLine, &l.item, &l.name, &l.qty)
		return
	})
	if err != nil {
		return false, err
	}
	if len(order) == 0 {
		var value decimal.Decimal
		err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(qty * unit_price), 0) FROM grn_lines WHERE grn_id = $1`, grnID).Scan(&value)
		return !value.IsPositive(), err
	}
	if len(got) == 0 {
		if !posting {
			return true, nil
		}
		ct, err := tx.Exec(ctx, `
			INSERT INTO grn_lines (grn_id, item_id, qty, unit_price, po_line_id, description)
			SELECT $1, item_id, qty - closed_qty - received_qty, unit_price, id, description FROM po_lines
			WHERE po_id = $2 AND qty - closed_qty > received_qty ORDER BY id`, grnID, poID)
		if err == nil && ct.RowsAffected() == 0 {
			err = fmt.Errorf("%w: everything on this purchase order has already been received", ErrConflict)
		}
		return true, err
	}

	now := map[int]decimal.Decimal{}
	for _, l := range got {
		match, repeated := -1, false
		if l.poLine != 0 {
			for i, o := range order {
				if o.id == l.poLine && o.item == l.item {
					match = i
				}
			}
		} else {
			// One line for the item, or one line still open, needs no choice.
			var all, open []int
			for i, o := range order {
				if o.item == l.item {
					all = append(all, i)
					if o.open().IsPositive() {
						open = append(open, i)
					}
				}
			}
			switch {
			case len(all) == 1:
				match = all[0]
			case len(open) == 1:
				match = open[0]
			default:
				repeated = len(all) > 1
			}
		}
		if match < 0 {
			if !repeated {
				return false, fmt.Errorf("%w: %s is not on this purchase order", ErrInvalidArgument, l.name)
			}
			if !posting {
				continue // chosen before it is posted
			}
			return false, fmt.Errorf("%w: %s is on this order more than once; choose which line was received", ErrInvalidArgument, l.name)
		}
		o := order[match]
		if _, err := tx.Exec(ctx, `UPDATE grn_lines SET po_line_id = $2, unit_price = $3 WHERE id = $1`, l.id, o.id, o.price); err != nil {
			return false, err
		}
		now[o.id] = now[o.id].Add(l.qty)
	}
	if !posting {
		return false, nil
	}
	for _, o := range order {
		if qty, ok := now[o.id]; ok && o.received.Add(qty).GreaterThan(o.limit) {
			left := decimal.Max(o.limit.Sub(o.received), decimal.Zero)
			return false, fmt.Errorf("%w: %s: %s ordered and %s already received, so at most %s more can be received, not %s",
				ErrConflict, o.name, o.ordered, o.received, left, qty)
		}
	}
	return false, nil
}

// insertGrnLines stores a receipt's lines. The order line each one names is
// checked by settleGrnLines.
func insertGrnLines(ctx context.Context, tx pgx.Tx, grnID string, lines []models.GrnLine) error {
	for _, ln := range lines {
		item := strings.TrimSpace(ln.ItemID)
		if item == "" && ln.PoLineID == nil || ln.Qty <= 0 || ln.UnitPrice < 0 {
			return fmt.Errorf("%w: invalid grn line qty/price/itemId", ErrInvalidArgument)
		}
		service := ""
		if ln.PoLineID != nil {
			// Say so plainly instead of failing on the foreign key.
			err := tx.QueryRow(ctx, `
				SELECT pl.description FROM po_lines pl JOIN grns g ON g.po_id = pl.po_id WHERE g.id = $1 AND pl.id = $2`,
				grnID, *ln.PoLineID).Scan(&service)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: a received line names a line of another purchase order", ErrInvalidArgument)
			}
			if err != nil {
				return err
			}
			if item == "" && service == "" {
				return fmt.Errorf("%w: a received line names no item", ErrInvalidArgument)
			}
		}
		// The received unit (blank = the item's base unit) is converted to the
		// base unit; the entered figures are kept beside it (migration 070).
		qty, price, enteredQty, enteredUOM, factor := ln.Qty, ln.UnitPrice, ln.Qty, canonicalUnit(ln.UOM), 1.0
		if item != "" {
			u, err := ResolveItemLine(ctx, tx, item, ln.Qty, ln.UOM, ln.UnitPrice, uom.Purchase)
			if err != nil {
				return err
			}
			qty, price, enteredQty, enteredUOM, factor = u.BaseQty, u.BasePrice, u.EnteredQty, u.EnteredUOM, u.Factor
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO grn_lines (grn_id, item_id, qty, unit_price, po_line_id, description, entered_qty, entered_uom, uom_factor, entered_unit_price)
			VALUES ($1,NULLIF($2,'')::uuid,$3,$4,$5,$6,$7,$8,$9,$10)`,
			grnID, item, qty, price, ln.PoLineID, service, enteredQty, enteredUOM, factor, ln.UnitPrice); err != nil {
			return err
		}
	}
	return nil
}

// loadGrnLines reads a receipt's lines as stored.
func loadGrnLines(ctx context.Context, q querier, grnID string) ([]models.GrnLine, error) {
	rows, err := q.Query(ctx, `SELECT COALESCE(item_id::text, ''), description, qty, unit_price, po_line_id, id, entered_qty, entered_uom, uom_factor FROM grn_lines WHERE grn_id = $1 ORDER BY id`, grnID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (l models.GrnLine, err error) {
		err = r.Scan(&l.ItemID, &l.Description, &l.Qty, &l.UnitPrice, &l.PoLineID, &l.ID, &l.EnteredQty, &l.EnteredUOM, &l.UOMFactor)
		return
	})
}

// SetItemOverReceipt sets how far over the ordered quantity one item may be
// received, in percent; nil returns it to the company setting.
func (p *Procurement) SetItemOverReceipt(ctx context.Context, itemID string, pct *float64, actor string) error {
	if pct != nil && (*pct < 0 || *pct > 100) {
		return fmt.Errorf("%w: the percentage must be between 0 and 100", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	ct, err := tx.Exec(ctx, `UPDATE items SET over_receipt_pct = $2 WHERE id::text = $1`, strings.TrimSpace(itemID), pct)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	detail := "over-receipt limit: company setting"
	if pct != nil {
		detail = fmt.Sprintf("over-receipt limit: %g%%", *pct)
	}
	if err := p.auditTx(ctx, tx, actor, "update", itemID, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
