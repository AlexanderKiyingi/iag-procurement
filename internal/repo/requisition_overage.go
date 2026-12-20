package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Orders above the requisition (plan 3.3). Several orders may be raised on one
// requisition, and nothing compared their sum with what was approved. The live
// orders on a requisition may not add up to more than its approved amount plus
// RequisitionOveragePct percent (10 by default), compared in base currency.
// Cancelled and rejected orders do not count; a requisition with no amount has
// no limit. Whether the order is refused or only warned about is
// EnforceRequisitionOverage.

// lockRequisition takes the requisition's row lock. As with contracts it must
// come before an order is pointed at the requisition: the foreign key takes a
// share lock on the row, and two orders each holding one while waiting for the
// exclusive lock would deadlock. Locking it also makes the count below see
// every order committed before this one.
func lockRequisition(ctx context.Context, tx pgx.Tx, reqID string) error {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return nil
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM requisitions WHERE id::text = $1 FOR UPDATE`, reqID).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil
	}
	return err
}

// checkRequisitionOverage applies the rule to a requisition after an order was
// added to it or raised on it, in the order's transaction. It returns the
// finding as a warning when the rule is not enforced.
func (p *Procurement) checkRequisitionOverage(ctx context.Context, tx pgx.Tx, reqID, actor string) ([]string, error) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return nil, nil
	}
	if err := lockRequisition(ctx, tx, reqID); err != nil {
		return nil, err
	}
	var total, rate decimal.Decimal
	var cur, docNo string
	var stamped bool
	err := tx.QueryRow(ctx, `
		SELECT total, COALESCE(currency, ''), COALESCE(fx_rate_to_base, 1), fx_rate_stamped_at IS NOT NULL, COALESCE(doc_no, '')
		FROM requisitions WHERE id::text = $1`, reqID).Scan(&total, &cur, &rate, &stamped, &docNo)
	if err == pgx.ErrNoRows || err == nil && !total.IsPositive() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	approved := toBaseAmount(total, rate)
	if !stamped || !rate.IsPositive() {
		approved, err = p.baseOf(ctx, tx, total, cur)
	}
	var ordered decimal.Decimal
	if err == nil {
		ordered, err = p.liveOrdersBase(ctx, tx, "requisition_id", reqID, "")
	}
	if errors.Is(err, ErrNoFXRate) {
		return nil, nil // no rate on file: the sum cannot be compared
	}
	if err != nil {
		return nil, err
	}
	pct := p.ctl().RequisitionOveragePct
	if pct < 0 {
		pct = 0
	}
	ceiling := approved.Mul(decimal.NewFromInt(100).Add(decimal.NewFromFloat(pct))).Div(decimal.NewFromInt(100))
	if !ordered.GreaterThan(ceiling) {
		return nil, nil
	}
	name := docNo
	if name == "" {
		name = "the requisition"
	} else {
		name = "Requisition " + name
	}
	msg := fmt.Sprintf("%s was approved for %s %s; its orders would add up to %s, more than the %s%% allowed over. Amend the requisition first.",
		name, BaseCurrency(), fmt2(approved), fmt2(ordered), decimal.NewFromFloat(pct).String())
	if p.ctl().EnforceRequisitionOverage {
		return nil, refuse(ErrConflict, msg)
	}
	if err := p.auditTx(ctx, tx, actor, "po.over_requisition", reqID, msg); err != nil {
		return nil, err
	}
	return []string{msg}, nil
}

// checkRequisitionOnEdit applies the rule to an edited order, but only for
// what the edit adds: it was put on the requisition, brought back to life, or
// grew. Editing the title or date, or taking value away, never meets it.
func (p *Procurement) checkRequisitionOnEdit(ctx context.Context, tx pgx.Tx, poID, curReq string, reqArg any, curStatus, nextStatus string,
	curTotal, newTotal float64, curCurrency, newCurrency, actor string) ([]string, error) {
	dead := func(s string) bool { return s == "rejected" || s == "cancelled" || s == "canceled" }
	if dead(nextStatus) {
		return nil, nil
	}
	req := curReq
	if s, ok := reqArg.(string); ok {
		req = s
	}
	if req == "" {
		return nil, nil
	}
	moved := !strings.EqualFold(req, curReq)
	grew := newTotal > curTotal || !strings.EqualFold(currencyOrBase(newCurrency), currencyOrBase(curCurrency))
	if !moved && !grew && !dead(curStatus) {
		return nil, nil
	}
	return p.checkRequisitionOverage(ctx, tx, req, actor)
}
