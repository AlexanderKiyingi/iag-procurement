package repo

import (
	"context"
	"errors"
	"fmt"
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
	// PlanItemID links the requisition to the procurement plan item it
	// fulfils (migration 045); "" unlinks. The item must be on the
	// requisition's own budget.
	PlanItemID *string
	// Lines replaces the requisition's line items (migration 046); an empty
	// slice clears them, nil leaves them alone. Priced lines set the total.
	// They travel with the assignment because both are optional extras on
	// the same create and PATCH bodies, written in the same transaction.
	Lines *[]RequisitionLineInput
}

func (a RequisitionAssignment) isZero() bool {
	return a.Buyer == nil && a.NextAction == nil && a.NextActionDue == nil && a.PlanItemID == nil && a.Lines == nil
}

// POPaymentTerms is a partial update of a purchase order's payment terms. Nil
// leaves the column alone; "" clears it.
type POPaymentTerms struct {
	Terms  *string
	Method *string
	// Delivery travels with the terms: both are agreed, not computed.
	Delivery PODelivery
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
	if err != nil {
		return err
	}
	if a.PlanItemID != nil {
		if err := applyRequisitionPlanItem(ctx, tx, id, strings.TrimSpace(*a.PlanItemID)); err != nil {
			return err
		}
	}
	if a.Lines != nil {
		return replaceRequisitionLines(ctx, tx, id, *a.Lines)
	}
	return nil
}

// applyRequisitionPlanItem sets or clears the plan link. A plan item on
// another budget is refused: the plan is per allocation, and the request
// spends from its own budget.
func applyRequisitionPlanItem(ctx context.Context, tx pgx.Tx, id, planItemID string) error {
	if planItemID == "" {
		_, err := tx.Exec(ctx, `UPDATE requisitions SET plan_item_id = NULL WHERE id = $1`, id)
		return err
	}
	var sameBudget bool
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(i.budget_id = r.budget_id, FALSE)
		FROM procurement_plan_items i, requisitions r
		WHERE i.id::text = $2 AND r.id = $1`, id, planItemID).Scan(&sameBudget)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: plan item %s does not exist", ErrInvalidArgument, planItemID)
	}
	if err != nil {
		return err
	}
	if !sameBudget {
		return fmt.Errorf("%w: the plan item is not on this request's budget allocation", ErrInvalidArgument)
	}
	_, err = tx.Exec(ctx, `UPDATE requisitions SET plan_item_id = $2::uuid WHERE id = $1`, id, planItemID)
	return err
}

func applyPOPaymentTerms(ctx context.Context, tx pgx.Tx, id string, t POPaymentTerms) error {
	if err := applyPODelivery(ctx, tx, id, t.Delivery); err != nil {
		return err
	}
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

// attachRequisitionAssignments fills Buyer / NextAction / NextActionDue /
// PlanItemID and the line items on already-loaded requisitions.
func attachRequisitionAssignments(ctx context.Context, q querier, rs []*models.Requisition) error {
	if len(rs) == 0 {
		return nil
	}
	if err := attachRequisitionLines(ctx, q, rs); err != nil {
		return err
	}
	ids := make([]string, 0, len(rs))
	byID := make(map[string][]*models.Requisition, len(rs))
	for _, r := range rs {
		ids = append(ids, r.ID)
		byID[r.ID] = append(byID[r.ID], r)
	}
	rows, err := q.Query(ctx, `
		SELECT id::text, COALESCE(buyer, ''), COALESCE(next_action, ''), next_action_due, COALESCE(plan_item_id::text, ''),
		       pm_project_id, COALESCE(cm_contract_id, ''), COALESCE(cm_contract_number, ''), cm_converted_at
		FROM requisitions WHERE id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, buyer, next, planItem, project, contractID, contractNo string
		var due, converted *time.Time
		if err := rows.Scan(&id, &buyer, &next, &due, &planItem, &project, &contractID, &contractNo, &converted); err != nil {
			return err
		}
		for _, r := range byID[id] {
			r.Buyer, r.NextAction, r.NextActionDue, r.PlanItemID = buyer, next, dayStr(due), planItem
			r.PMProjectID, r.ContractID, r.ContractNumber = project, contractID, contractNo
			if converted != nil {
				r.ConvertedToContractAt = converted.UTC().Format(time.RFC3339)
			}
		}
	}
	return rows.Err()
}

// attachPOPaymentTerms fills PaymentTerms / PaymentMethod and the supplier's
// acknowledgement (migration 047) on already-loaded purchase orders.
func attachPOPaymentTerms(ctx context.Context, q querier, pos []*models.Po) error {
	if len(pos) == 0 {
		return nil
	}
	if err := attachPODelivery(ctx, q, pos); err != nil {
		return err
	}
	ids := make([]string, 0, len(pos))
	byID := make(map[string][]*models.Po, len(pos))
	for _, po := range pos {
		ids = append(ids, po.ID)
		byID[po.ID] = append(byID[po.ID], po)
	}
	rows, err := q.Query(ctx, `
		SELECT po.id::text, COALESCE(po.payment_terms, ''), COALESCE(po.payment_method, ''), po.ack_status, po.ack_note, po.ack_at,
		       COALESCE(po.contract_id::text, ''), COALESCE(NULLIF(po.cm_contract_id, ''), c.cm_contract_id, '')
		FROM purchase_orders po LEFT JOIN contracts c ON c.id = po.contract_id
		WHERE po.id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, terms, method, ackStatus, ackNote, contractID, cmContractID string
		var ackAt *time.Time
		if err := rows.Scan(&id, &terms, &method, &ackStatus, &ackNote, &ackAt, &contractID, &cmContractID); err != nil {
			return err
		}
		for _, po := range byID[id] {
			po.PaymentTerms, po.PaymentMethod = terms, method
			po.ContractID, po.CMContractID = contractID, cmContractID
			po.AckStatus, po.AckNote = ackStatus, ackNote
			if ackAt != nil {
				po.AckAt = ackAt.UTC().Format(time.RFC3339)
			}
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
