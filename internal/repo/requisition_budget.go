package repo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/jackc/pgx/v5"
)

type chargeOtherDeptKey struct{}

// WithChargeOtherDept marks the context as acting for a caller who holds
// procurement.charge_other_dept, which exempts it from the requisition
// budget/department match (decision D2).
func WithChargeOtherDept(ctx context.Context) context.Context {
	return context.WithValue(ctx, chargeOtherDeptKey{}, true)
}

func canChargeOtherDept(ctx context.Context) bool {
	v, _ := ctx.Value(chargeOtherDeptKey{}).(bool)
	return v
}

// deptsMatch reports whether a requisition department and a budget department
// name the same cost centre after alias normalisation ("Production" = "PROD").
// A blank side cannot be checked and matches.
func deptsMatch(reqDept, budgetDept string) bool {
	reqDept, budgetDept = strings.TrimSpace(reqDept), strings.TrimSpace(budgetDept)
	if reqDept == "" || budgetDept == "" {
		return true
	}
	if strings.EqualFold(CanonicalDeptCode(reqDept), CanonicalDeptCode(budgetDept)) {
		return true
	}
	for _, c := range deptMatchCandidates(reqDept) {
		if strings.EqualFold(c, budgetDept) {
			return true
		}
	}
	for _, c := range deptMatchCandidates(budgetDept) {
		if strings.EqualFold(c, reqDept) {
			return true
		}
	}
	return false
}

// resolveRequisitionBudget returns the envelope a requisition is charged to.
// A blank budgetID resolves the department's open envelope
// (ResolveBudgetForDept). A named one must exist and belong to the
// requisition's department, unless the caller may charge other departments.
func (p *Procurement) resolveRequisitionBudget(ctx context.Context, q querier, dept, budgetID string) (string, error) {
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" {
		id, err := p.ResolveBudgetForDept(ctx, dept)
		if errors.Is(err, ErrNoBudget) {
			return "", fmt.Errorf("%w: no open budget for dept %q; pass budgetId", ErrInvalidArgument, strings.TrimSpace(dept))
		}
		return id, err
	}
	var code, budgetDept string
	err := q.QueryRow(ctx, `SELECT code, dept FROM budgets WHERE id::text = $1`, budgetID).Scan(&code, &budgetDept)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: budget %s does not exist", ErrInvalidArgument, budgetID)
	}
	if err != nil {
		return "", err
	}
	if !canChargeOtherDept(ctx) && !deptsMatch(dept, budgetDept) {
		return "", fmt.Errorf("%w: budget %s belongs to %s, not %s", ErrInvalidArgument, code, strings.TrimSpace(budgetDept), strings.TrimSpace(dept))
	}
	return budgetID, nil
}

// requisitionLocked reports whether a requisition's money fields are frozen:
// once approved, its total, currency, department and budget are what the
// pre-commit was booked against.
func requisitionLocked(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "ordered", "closed":
		return true
	}
	return false
}

// ErrRequisitionLocked is returned for a money edit on an approved requisition.
var ErrRequisitionLocked = fmt.Errorf("%w: requisition is approved; amend it through the desk chain", ErrConflict)

func strChanged(next *string, cur string) bool {
	return next != nil && !strings.EqualFold(strings.TrimSpace(*next), strings.TrimSpace(cur))
}

func floatChanged(next *float64, cur float64) bool {
	return next != nil && math.Abs(*next-cur) > 0.005
}

// assertRequisitionOrderable refuses a PO (create or RFQ award) against a
// linked requisition that has not cleared procurement approval. "Ordered" is
// accepted so a requisition can be split across several POs. A PO with no
// linked requisition is left to the budget gate.
func assertRequisitionOrderable(ctx context.Context, tx pgx.Tx, reqID string) error {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return nil
	}
	var status, contractNo string
	var converted bool
	err := tx.QueryRow(ctx, `
		SELECT status, cm_converted_at IS NOT NULL, COALESCE(cm_contract_number, cm_contract_id, '')
		FROM requisitions WHERE id::text = $1`, reqID).Scan(&status, &converted, &contractNo)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: requisition %s does not exist", ErrInvalidArgument, reqID)
	}
	if err != nil {
		return err
	}
	if converted {
		// Contract-management converted it into a contract: buying it here
		// as well would commit the same spend twice.
		return fmt.Errorf("%w: requisition %s was converted into contract %s in contract management; buy against that contract", ErrConflict, reqID, contractNo)
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "ordered":
		return nil
	}
	return fmt.Errorf("%w: requisition %s is %s; a purchase order needs an approved requisition", ErrInvalidArgument, reqID, status)
}
