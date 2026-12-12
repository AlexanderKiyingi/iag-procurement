package repo

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// Migration 044 columns: requisition work assignment and PO payment terms.
//
// They are read by a follow-up query keyed on the ids already loaded rather
// than by widening every SELECT/Scan list that returns a requisition or a PO,
// so the many read paths stay as they are and cannot drift out of step.

// RequisitionAssignment is a partial update of a requisition's work
// assignment. A nil field leaves the column alone; a field pointing at "" (or,
// for NextActionDue, at a nil time) clears it.
type RequisitionAssignment struct {
	Buyer         *string
	NextAction    *string
	NextActionDue **time.Time
}

func (a RequisitionAssignment) isZero() bool {
	return a.Buyer == nil && a.NextAction == nil && a.NextActionDue == nil
}

// POPaymentTerms is a partial update of a purchase order's payment terms. Nil
// leaves the column alone; "" clears it.
type POPaymentTerms struct {
	Terms  *string
	Method *string
}

func (t POPaymentTerms) isZero() bool { return t.Terms == nil && t.Method == nil }

// firstAssignment / firstTerms unwrap the optional trailing argument the
// write paths take, so existing callers need no change.
func firstAssignment(a []RequisitionAssignment) RequisitionAssignment {
	if len(a) == 0 {
		return RequisitionAssignment{}
	}
	return a[0]
}

func firstTerms(t []POPaymentTerms) POPaymentTerms {
	if len(t) == 0 {
		return POPaymentTerms{}
	}
	return t[0]
}

// textArg turns an optional text field into (set, value) for a
// CASE WHEN set THEN NULLIF(value, empty) ELSE column END update.
func textArg(v *string) (bool, string) {
	if v == nil {
		return false, ""
	}
	return true, strings.TrimSpace(*v)
}

func applyRequisitionAssignment(ctx context.Context, tx pgx.Tx, id string, a RequisitionAssignment) error {
	if a.isZero() {
		return nil
	}
	setBuyer, buyer := textArg(a.Buyer)
	setNext, next := textArg(a.NextAction)
	setDue := a.NextActionDue != nil
	var due *time.Time
	if setDue {
		due = *a.NextActionDue
	}
	_, err := tx.Exec(ctx, `
		UPDATE requisitions SET
			buyer = CASE WHEN $2::bool THEN NULLIF($3::text, '') ELSE buyer END,
			next_action = CASE WHEN $4::bool THEN NULLIF($5::text, '') ELSE next_action END,
			next_action_due = CASE WHEN $6::bool THEN $7::date ELSE next_action_due END
		WHERE id = $1`,
		id, setBuyer, buyer, setNext, next, setDue, due)
	return err
}

func applyPOPaymentTerms(ctx context.Context, tx pgx.Tx, id string, t POPaymentTerms) error {
	if t.isZero() {
		return nil
	}
	setTerms, terms := textArg(t.Terms)
	setMethod, method := textArg(t.Method)
	_, err := tx.Exec(ctx, `
		UPDATE purchase_orders SET
			payment_terms = CASE WHEN $2::bool THEN NULLIF($3::text, '') ELSE payment_terms END,
			payment_method = CASE WHEN $4::bool THEN NULLIF($5::text, '') ELSE payment_method END
		WHERE id = $1`,
		id, setTerms, terms, setMethod, method)
	return err
}

// attachRequisitionAssignments fills Buyer / NextAction / NextActionDue on
// already-loaded requisitions with one query.
func attachRequisitionAssignments(ctx context.Context, q querier, rs []*models.Requisition) error {
	if len(rs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rs))
	byID := make(map[string][]*models.Requisition, len(rs))
	for _, r := range rs {
		ids = append(ids, r.ID)
		byID[r.ID] = append(byID[r.ID], r)
	}
	rows, err := q.Query(ctx, `
		SELECT id::text, COALESCE(buyer, ''), COALESCE(next_action, ''), next_action_due
		FROM requisitions WHERE id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, buyer, next string
		var due *time.Time
		if err := rows.Scan(&id, &buyer, &next, &due); err != nil {
			return err
		}
		for _, r := range byID[id] {
			r.Buyer, r.NextAction, r.NextActionDue = buyer, next, dayStr(due)
		}
	}
	return rows.Err()
}

// attachPOPaymentTerms fills PaymentTerms / PaymentMethod on already-loaded
// purchase orders with one query.
func attachPOPaymentTerms(ctx context.Context, q querier, pos []*models.Po) error {
	if len(pos) == 0 {
		return nil
	}
	ids := make([]string, 0, len(pos))
	byID := make(map[string][]*models.Po, len(pos))
	for _, po := range pos {
		ids = append(ids, po.ID)
		byID[po.ID] = append(byID[po.ID], po)
	}
	rows, err := q.Query(ctx, `
		SELECT id::text, COALESCE(payment_terms, ''), COALESCE(payment_method, '')
		FROM purchase_orders WHERE id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, terms, method string
		if err := rows.Scan(&id, &terms, &method); err != nil {
			return err
		}
		for _, po := range byID[id] {
			po.PaymentTerms, po.PaymentMethod = terms, method
		}
	}
	return rows.Err()
}

func requisitionPtrs(rs []models.Requisition) []*models.Requisition {
	out := make([]*models.Requisition, len(rs))
	for i := range rs {
		out[i] = &rs[i]
	}
	return out
}

func poPtrs(pos []models.Po) []*models.Po {
	out := make([]*models.Po, len(pos))
	for i := range pos {
		out[i] = &pos[i]
	}
	return out
}
