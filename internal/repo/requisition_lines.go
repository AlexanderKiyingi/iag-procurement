package repo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// Requisition line items (migration 046, frontend plan decision D1).
//
// Lines are optional. When a requisition carries lines with estimated prices,
// its total is their sum, so the budget check and pre-commit see what the
// lines add up to. Lines are part of the money a requisition asks for: once
// approval has frozen the requisition they cannot change, like its total.

// RequisitionLineInput is one line as the form sends it.
type RequisitionLineInput struct {
	ItemID      string  `json:"itemId"`
	Description string  `json:"description"`
	Qty         float64 `json:"qty"`
	UOM         string  `json:"uom"`
	// Service marks work rather than goods; ignored on a line with an item.
	Service      bool    `json:"service"`
	EstUnitPrice float64 `json:"estUnitPrice"`
}

// requisitionLinesTotal is Σ qty × estUnitPrice, rounded to cents; ok is
// false when no line carries a price, so the typed total stands.
func requisitionLinesTotal(lines []RequisitionLineInput) (float64, bool) {
	sum, priced := 0.0, false
	for _, l := range lines {
		if l.EstUnitPrice > 0 {
			priced = true
		}
		sum += l.Qty * l.EstUnitPrice
	}
	return math.Round(sum*100) / 100, priced
}

// validateRequisitionLines checks lines before anything is written.
func validateRequisitionLines(lines []RequisitionLineInput) error {
	if len(lines) > 200 {
		return fmt.Errorf("%w: a requisition takes at most 200 lines", ErrInvalidArgument)
	}
	for i, l := range lines {
		if strings.TrimSpace(l.ItemID) == "" && strings.TrimSpace(l.Description) == "" {
			return fmt.Errorf("%w: line %d needs an item or a description", ErrInvalidArgument, i+1)
		}
		if !(l.Qty > 0) {
			return fmt.Errorf("%w: line %d: qty must be above zero", ErrInvalidArgument, i+1)
		}
		if l.EstUnitPrice < 0 || math.IsNaN(l.EstUnitPrice) {
			return fmt.Errorf("%w: line %d: estUnitPrice cannot be negative", ErrInvalidArgument, i+1)
		}
	}
	return nil
}

// totalFromLines returns the total to store: the lines' sum when they are
// priced, else the typed total.
func totalFromLines(lines *[]RequisitionLineInput, typed *float64) *float64 {
	if lines == nil {
		return typed
	}
	if sum, ok := requisitionLinesTotal(*lines); ok {
		return &sum
	}
	return typed
}

// replaceRequisitionLines swaps a requisition's lines for lines (none clears
// them). A catalogue item fills a blank description and unit.
func replaceRequisitionLines(ctx context.Context, tx pgx.Tx, reqID string, lines []RequisitionLineInput) error {
	if _, err := tx.Exec(ctx, `DELETE FROM requisition_lines WHERE requisition_id = $1::uuid`, reqID); err != nil {
		return err
	}
	for i, l := range lines {
		item := strings.TrimSpace(l.ItemID)
		desc, unit := strings.TrimSpace(l.Description), strings.TrimSpace(l.UOM)
		qty, price := l.Qty, l.EstUnitPrice
		enteredQty, enteredUOM, factor, enteredPrice := l.Qty, canonicalUnit(unit), 1.0, l.EstUnitPrice
		if item != "" {
			var name string
			err := tx.QueryRow(ctx, `SELECT name FROM items WHERE id::text = $1`, item).Scan(&name)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: line %d: that item does not exist", ErrInvalidArgument, i+1)
			}
			if err != nil {
				return err
			}
			if desc == "" {
				desc = name
			}
			// Quantity and estimate are entered in unit (blank = the item's
			// base unit) and stored in the base unit.
			u, err := ResolveItemLine(ctx, tx, item, l.Qty, unit, l.EstUnitPrice, uom.Purchase)
			if err != nil {
				return fmt.Errorf("line %d: %w", i+1, err)
			}
			qty, price, unit = u.BaseQty, u.BasePrice, u.BaseUOM
			enteredQty, enteredUOM, factor, enteredPrice = u.EnteredQty, u.EnteredUOM, u.Factor, u.EnteredPrice
		} else {
			unit = enteredUOM
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO requisition_lines (requisition_id, line_no, item_id, description, qty, uom, est_unit_price, service,
			                               entered_qty, entered_uom, uom_factor, entered_est_unit_price)
			VALUES ($1::uuid, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			reqID, i+1, item, desc, qty, unit, price, l.Service && item == "",
			enteredQty, enteredUOM, factor, enteredPrice); err != nil {
			return err
		}
	}
	return nil
}

// attachRequisitionLines fills Lines on each requisition (an empty slice when
// it has none).
func attachRequisitionLines(ctx context.Context, q querier, rs []*models.Requisition) error {
	if len(rs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rs))
	byID := map[string][]*models.Requisition{}
	for _, r := range rs {
		r.Lines = []models.RequisitionLine{}
		ids = append(ids, r.ID)
		byID[r.ID] = append(byID[r.ID], r)
	}
	rows, err := q.Query(ctx, `
		SELECT requisition_id::text, id::text, line_no, COALESCE(item_id::text, ''), description, qty::float8, uom, est_unit_price::float8, service,
		       entered_qty::float8, entered_uom, uom_factor::float8, entered_est_unit_price::float8
		FROM requisition_lines WHERE requisition_id = ANY($1::text[]::uuid[])
		ORDER BY requisition_id, line_no`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var reqID string
		var l models.RequisitionLine
		if err := rows.Scan(&reqID, &l.ID, &l.LineNo, &l.ItemID, &l.Description, &l.Qty, &l.UOM, &l.EstUnitPrice, &l.Service,
			&l.EnteredQty, &l.EnteredUOM, &l.UOMFactor, &l.EnteredEstPrice); err != nil {
			return err
		}
		l.EstTotal = math.Round(l.Qty*l.EstUnitPrice*100) / 100
		for _, r := range byID[reqID] {
			r.Lines = append(r.Lines, l)
		}
	}
	return rows.Err()
}

// requisitionRfqLines are a requisition's lines as RFQ lines (nil when it has
// none), for an RFQ raised without lines of its own.
func requisitionRfqLines(ctx context.Context, tx pgx.Tx, reqID string) ([]RfqLineInput, error) {
	rows, err := tx.Query(ctx, `
		SELECT COALESCE(item_id::text, ''), description, qty::float8, uom, service
		FROM requisition_lines WHERE requisition_id::text = $1 ORDER BY line_no`, reqID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RfqLineInput
	for rows.Next() {
		var l RfqLineInput
		if err := rows.Scan(&l.ItemID, &l.Description, &l.Qty, &l.UOM, &l.Service); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// sameRequisitionLines reports whether lines match what is stored, so a form
// that sends the lines back unchanged is not taken for an edit.
func sameRequisitionLines(ctx context.Context, tx pgx.Tx, reqID string, lines []RequisitionLineInput) (bool, error) {
	// A form may send back the lines as typed (entered) or as it read them
	// (base unit); either is unchanged.
	rows, err := tx.Query(ctx, `
		SELECT COALESCE(item_id::text, ''), description, qty::float8, uom, est_unit_price::float8, service,
		       COALESCE(entered_qty, qty)::float8, COALESCE(NULLIF(entered_uom, ''), uom),
		       COALESCE(entered_est_unit_price, est_unit_price)::float8
		FROM requisition_lines WHERE requisition_id = $1::uuid ORDER BY line_no`, reqID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var item, desc, unit, enteredUnit string
		var qty, price, enteredQty, enteredPrice float64
		var service bool
		if err := rows.Scan(&item, &desc, &qty, &unit, &price, &service, &enteredQty, &enteredUnit, &enteredPrice); err != nil {
			return false, err
		}
		if i >= len(lines) {
			return false, rows.Err()
		}
		l := lines[i]
		i++
		if strings.TrimSpace(l.ItemID) != item || (l.Service && item == "") != service {
			return false, nil
		}
		asBase := l.Qty == qty && l.EstUnitPrice == price
		asEntered := l.Qty == enteredQty && l.EstUnitPrice == enteredPrice
		if !asBase && !asEntered {
			return false, nil
		}
		// A blank description or unit was filled from the item on save.
		if d := strings.TrimSpace(l.Description); d != "" && d != desc {
			return false, nil
		}
		if u := canonicalUnit(l.UOM); u != "" {
			if !(asBase && u == canonicalUnit(unit)) && !(asEntered && u == canonicalUnit(enteredUnit)) {
				return false, nil
			}
		}
	}
	return i == len(lines), rows.Err()
}
