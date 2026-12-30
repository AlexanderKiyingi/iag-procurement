package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/models"
)

// A line with no item is a service (migration 066): named by its description,
// received by accepting the work, expensed and never stocked.

// checkPOLine refuses a line that buys nothing nameable. A line with an item
// takes its name and unit from the item.
func checkPOLine(ln *models.PoLine) error {
	ln.ItemID, ln.Description = strings.TrimSpace(ln.ItemID), strings.TrimSpace(ln.Description)
	ln.UOM, ln.WorkOrderNum = strings.TrimSpace(ln.UOM), strings.TrimSpace(ln.WorkOrderNum)
	if ln.ItemID != "" {
		// The line takes its name from the item. Its UOM is kept: it names the
		// unit Qty and Price are entered in (blank = the item's base unit) and
		// insertPOLine converts it.
		ln.Description = ""
	} else if ln.Description == "" {
		return fmt.Errorf("%w: each line needs an item, or a description of the service", ErrInvalidArgument)
	}
	if ln.Qty <= 0 || ln.Price < 0 {
		return fmt.Errorf("%w: invalid line qty/price", ErrInvalidArgument)
	}
	return nil
}

// poLineStore is an order line as written: qty and price in the item's base
// unit, the entered figures beside them (migration 070).
type poLineStore struct {
	qty, price, enteredQty, enteredPrice, factor float64
	uom, enteredUOM                              string
}

// poLineUnits works out what to store for a line. An item line is converted
// from the unit it was entered in; a service line keeps its free-text unit
// (a known label is canonicalised).
func poLineUnits(ctx context.Context, q querier, ln models.PoLine) (poLineStore, error) {
	if strings.TrimSpace(ln.ItemID) == "" {
		u := canonicalUnit(ln.UOM)
		return poLineStore{qty: ln.Qty, price: ln.Price, enteredQty: ln.Qty, enteredPrice: ln.Price, factor: 1, uom: u, enteredUOM: u}, nil
	}
	u, err := ResolveItemLine(ctx, q, ln.ItemID, ln.Qty, ln.UOM, ln.Price, uom.Purchase)
	if err != nil {
		return poLineStore{}, err
	}
	// An item line's unit is the item's: the column stays blank, as before.
	return poLineStore{qty: u.BaseQty, price: u.BasePrice, enteredQty: u.EnteredQty, enteredPrice: u.EnteredPrice, factor: u.Factor, enteredUOM: u.EnteredUOM}, nil
}

func insertPOLine(ctx context.Context, tx pgx.Tx, poID string, ln models.PoLine) error {
	s, err := poLineUnits(ctx, tx, ln)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO po_lines (po_id, item_id, qty, unit_price, description, uom, work_order_num,
		                      entered_qty, entered_uom, uom_factor, entered_unit_price)
		VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		poID, ln.ItemID, s.qty, s.price, ln.Description, s.uom, ln.WorkOrderNum,
		s.enteredQty, s.enteredUOM, s.factor, s.enteredPrice)
	return err
}

// ServiceAcceptance is a department confirming that the work on a receipt was
// done. Actor is who signs; OwnDept says whether they head a department and
// MayAcceptAny that they hold procurement.accept_service.
type ServiceAcceptance struct {
	From, To     time.Time
	Actor        string
	OwnDept      func(dept string) bool
	MayAcceptAny bool
}

// AcceptService signs off the service lines of a draft receipt, which then can
// be posted. The requester, the head of the requesting department, or a holder
// of procurement.accept_service signs; never the person who raised or is
// buying the order.
func (p *Procurement) AcceptService(ctx context.Context, grnID string, in ServiceAcceptance) error {
	if in.From.IsZero() || in.To.IsZero() || in.To.Before(in.From) {
		return fmt.Errorf("%w: give the first and last day of the work, in order", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var status, acceptedBy, raisedBy, buyer, requester, dept string
	var services int
	err = tx.QueryRow(ctx, `
		SELECT g.status, g.accepted_by, COALESCE(po.created_by, ''), COALESCE(r.buyer, ''), COALESCE(r.requester, ''),
		       COALESCE(NULLIF(btrim(r.dept), ''), NULLIF(btrim(b.dept), ''), ''),
		       (SELECT count(*) FROM grn_lines gl WHERE gl.grn_id = g.id AND gl.item_id IS NULL)
		FROM grns g
		LEFT JOIN purchase_orders po ON po.id = g.po_id
		LEFT JOIN requisitions r ON r.id = po.requisition_id
		LEFT JOIN budgets b ON b.id = po.budget_id
		WHERE g.id::text = $1 FOR UPDATE OF g`, strings.TrimSpace(grnID),
	).Scan(&status, &acceptedBy, &raisedBy, &buyer, &requester, &dept, &services)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	switch {
	case sameActor(raisedBy, in.Actor) || sameActor(buyer, in.Actor):
		return fmt.Errorf("%w: the buyer cannot accept the work; someone in the department that asked for it must", ErrForbidden)
	case !in.MayAcceptAny && !sameActor(requester, in.Actor) && (dept == "" || in.OwnDept == nil || !in.OwnDept(dept)):
		return fmt.Errorf("%w: only the requester or the head of the department can accept this work", ErrForbidden)
	case services == 0:
		return fmt.Errorf("%w: this receipt has no service to accept", ErrInvalidArgument)
	case grnPosted(status):
		return fmt.Errorf("%w: this receipt is already posted", ErrConflict)
	case canonicalGrnStatus(status) == "Cancelled" || canonicalGrnStatus(status) == "Rejected":
		return fmt.Errorf("%w: this receipt is %s", ErrConflict, strings.ToLower(status))
	case acceptedBy != "":
		return fmt.Errorf("%w: this work is already accepted", ErrConflict)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE grns SET accepted_by = $2, accepted_at = now(), service_from = $3, service_to = $4 WHERE id::text = $1`,
		strings.TrimSpace(grnID), in.Actor, in.From, in.To); err != nil {
		return err
	}
	if err := p.auditTx(ctx, tx, in.Actor, "accept", strings.TrimSpace(grnID),
		fmt.Sprintf("work accepted for %s to %s", in.From.Format("2006-01-02"), in.To.Format("2006-01-02"))); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// assertServiceAccepted refuses posting a receipt whose service lines nobody
// has signed for.
func assertServiceAccepted(ctx context.Context, tx pgx.Tx, grnID string) error {
	var waiting bool
	if err := tx.QueryRow(ctx, `
		SELECT accepted_by = '' AND EXISTS (SELECT 1 FROM grn_lines WHERE grn_id = grns.id AND item_id IS NULL)
		FROM grns WHERE id = $1`, grnID).Scan(&waiting); err != nil {
		return err
	}
	if waiting {
		return fmt.Errorf("%w: the department must accept the work before this receipt is posted", ErrConflict)
	}
	return nil
}

// clearServiceAcceptance drops the sign-off when what was signed for changes.
func clearServiceAcceptance(ctx context.Context, tx pgx.Tx, grnID string) error {
	_, err := tx.Exec(ctx, `UPDATE grns SET accepted_by = '', accepted_at = NULL, service_from = NULL, service_to = NULL WHERE id = $1 AND accepted_by <> ''`, grnID)
	return err
}

// attachServiceAcceptance fills in the sign-off on receipts that have one.
func attachServiceAcceptance(ctx context.Context, q querier, grns []*models.Grn) error {
	byID := map[string]*models.Grn{}
	ids := make([]string, 0, len(grns))
	for _, g := range grns {
		byID[g.ID] = g
		ids = append(ids, g.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `
		SELECT id::text, accepted_by, accepted_at, service_from, service_to FROM grns WHERE id::text = ANY($1) AND accepted_by <> ''`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, by string
		var at, from, to *time.Time
		if err := rows.Scan(&id, &by, &at, &from, &to); err != nil {
			return err
		}
		g := byID[id]
		g.AcceptedBy, g.ServiceFrom, g.ServiceTo = by, dayStr(from), dayStr(to)
		if at != nil {
			g.AcceptedAt = at.UTC().Format(time.RFC3339)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	// Reversed receipts: who reversed them, when and why (migration 076).
	rev, err := q.Query(ctx, `
		SELECT id::text, reversed_by, reversed_at, reversal_reason FROM grns WHERE id::text = ANY($1) AND reversed_at IS NOT NULL`, ids)
	if err != nil {
		return err
	}
	defer rev.Close()
	for rev.Next() {
		var id, by, why string
		var at time.Time
		if err := rev.Scan(&id, &by, &at, &why); err != nil {
			return err
		}
		g := byID[id]
		g.ReversedBy, g.ReversedAt, g.ReversalReason = by, at.UTC().Format(time.RFC3339), why
	}
	return rev.Err()
}

func grnPtrs(in []models.Grn) []*models.Grn {
	out := make([]*models.Grn, len(in))
	for i := range in {
		out[i] = &in[i]
	}
	return out
}

// grnServices reads a receipt's service lines for procurement.grn.posted.
func grnServices(ctx context.Context, tx pgx.Tx, grnID string) ([]events.GrnPostedService, error) {
	rows, err := tx.Query(ctx, `
		SELECT gl.description, gl.qty::float8, gl.unit_price::float8, COALESCE(gl.po_line_id, 0), COALESCE(pl.work_order_num, '')
		FROM grn_lines gl LEFT JOIN po_lines pl ON pl.id = gl.po_line_id
		WHERE gl.grn_id = $1 AND gl.item_id IS NULL ORDER BY gl.id`, grnID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[events.GrnPostedService])
}
