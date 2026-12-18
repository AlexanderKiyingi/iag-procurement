package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Fleet fuel requisitions end differently from every other requisition. No
// purchase order is raised and nothing is received: fleet buys the fuel at a
// station and reports it on fleet.fuel.recorded, and finance books the payable
// from that same event. So the two ways a requisition normally gives back its
// reservation — liquidation by a PO, or rejection — never happen, and before
// this an approved fuel requisition held its pre-commitment forever while the
// actual spend was booked again by finance: the envelope paid for fuel twice.
//
// These two transitions close that loop:
//
//	fleet cancels an approved request  -> WithdrawFleetFuelRequisition
//	fleet fulfils it (fuel recorded)   -> SettleFleetFuelRequisition
//
// Both release the reservation through applyBudgetCommitment's "rejected"
// branch, so the amount released is always exactly the amount reserved.

const (
	fleetOrigin = "fleet"

	// FleetFuelStatusCancelled is a requisition fleet withdrew.
	FleetFuelStatusCancelled = "Cancelled"
	// FleetFuelStatusFulfilled is a requisition whose fuel has been drawn and
	// booked to the envelope as spent.
	FleetFuelStatusFulfilled = "Fulfilled"
)

// fleetFuelTerminal is every status after which a fleet event changes nothing.
var fleetFuelTerminal = map[string]bool{
	"cancelled": true, "fulfilled": true, "rejected": true,
	"ordered": true, "closed": true,
}

// lockFleetRequisition resolves and locks the requisition imported for a fleet
// fuel request. ErrNotFound when fleet's request never reached procurement.
func (p *Procurement) lockFleetRequisition(ctx context.Context, tx pgx.Tx, originRef string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		SELECT id::text FROM requisitions
		WHERE origin_system = $1 AND origin_ref = $2`, fleetOrigin, strings.TrimSpace(originRef),
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// closeDeskChain ends an open desk chain so the requisition leaves every desk
// queue. A chain that already finished keeps its outcome.
func closeDeskChain(ctx context.Context, tx pgx.Tx, reqID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE requisition_approval_state
		SET status = 'cancelled', desk = '', updated_at = NOW()
		WHERE requisition_id = $1 AND status IN ('draft', 'in_flight', 'returned_for_amendment')`, reqID)
	return err
}

// WithdrawFleetFuelRequisition withdraws the requisition imported for a fuel
// request fleet cancelled, returning any reservation to the envelope.
// Idempotent: a missing or already-terminal requisition is a no-op (false).
func (p *Procurement) WithdrawFleetFuelRequisition(ctx context.Context, originRef, actor string) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	id, err := p.lockFleetRequisition(ctx, tx, originRef)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	req, committed, preReleased, _, _, err := p.lockRequisitionForApproval(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if fleetFuelTerminal[strings.ToLower(strings.TrimSpace(req.Status))] {
		return false, nil
	}

	if err := p.applyBudgetCommitment(ctx, tx, id, "rejected", committed, preReleased, req.BudgetID, money(req.Total)); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = $2 WHERE id = $1`, id, FleetFuelStatusCancelled); err != nil {
		return false, err
	}
	if err := closeDeskChain(ctx, tx, id); err != nil {
		return false, err
	}
	detail := fmt.Sprintf("fleet cancelled fuel request %s (was %s)", originRef, req.Status)
	if err := p.auditTx(ctx, tx, actorOrFleet(actor), "procurement.request.withdraw", id, detail); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// FleetFuelSettlement is what fleet reports when the fuel was drawn.
type FleetFuelSettlement struct {
	OriginRef   string  // the fleet fuel request id
	DocumentRef string  // fleet:<fuel record id>, the payable finance books
	Amount      float64 // actual total at the pump
	Currency    string
}

// SettleFleetFuelRequisition moves a fuel requisition from reserved to spent:
// the pre-commitment is released and the actual amount is added to the
// envelope's spent, which is what finance books as the payable. Idempotent on
// the Fulfilled status (false when there was nothing to do).
//
// It settles whatever state the requisition is in, short of withdrawn or
// already settled: the fuel has been drawn, and an envelope that ignores spend
// because the desks had not finished is wrong in a worse way than one that
// shows it. When the desks had not finished, the audit entry says so.
//
// Envelope balances are in the base currency, so the amount is converted at
// the current rate. Spend in a currency with no rate to base is not added to
// spent, but the reservation is still released and the gap is recorded in the
// audit entry.
func (p *Procurement) SettleFleetFuelRequisition(ctx context.Context, s FleetFuelSettlement) (bool, error) {
	if s.Amount < 0 {
		return false, fmt.Errorf("%w: amount must not be negative", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	id, err := p.lockFleetRequisition(ctx, tx, s.OriginRef)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	req, committed, preReleased, _, _, err := p.lockRequisitionForApproval(ctx, tx, id)
	if err != nil {
		return false, err
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "fulfilled" || status == "cancelled" {
		return false, nil
	}

	if err := p.applyBudgetCommitment(ctx, tx, id, "rejected", committed, preReleased, req.BudgetID, money(req.Total)); err != nil {
		return false, err
	}

	detail := fmt.Sprintf("fuel drawn for %s: %s %.2f %s (requisition %.2f %s, was %s)",
		s.OriginRef, s.DocumentRef, s.Amount, s.Currency, req.Total, req.Currency, req.Status)
	budgetID := strings.TrimSpace(req.BudgetID)
	baseAmount := money(s.Amount)
	rateKnown := true
	if cur := currencyOrBase(s.Currency); !strings.EqualFold(cur, BaseCurrency()) && baseAmount.IsPositive() {
		rate, ok, err := p.lookupFXRateToBase(ctx, tx, cur)
		if err != nil {
			return false, err
		}
		rateKnown = ok
		if ok {
			baseAmount = toBaseAmount(money(s.Amount), rate)
		}
	}
	switch {
	case budgetID == "":
		detail += "; no budget linked, spend not booked to an envelope"
	case !rateKnown:
		detail += fmt.Sprintf("; no %s→%s rate, spend not booked to the envelope",
			currencyOrBase(s.Currency), BaseCurrency())
	case baseAmount.IsPositive():
		tag, err := tx.Exec(ctx, `
			UPDATE budgets
			SET spent = spent + $2,
			    remaining = allocated - pre_committed - committed - (spent + $2)
			WHERE id = $1`, budgetID, baseAmount)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() > 0 {
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID); err != nil {
				return false, err
			}
		} else {
			detail += "; linked budget not found, spend not booked"
		}
	}
	if !procurementAuthorized(status) {
		detail += "; drawn before the approval chain finished"
	}

	if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = $2 WHERE id = $1`, id, FleetFuelStatusFulfilled); err != nil {
		return false, err
	}
	if err := closeDeskChain(ctx, tx, id); err != nil {
		return false, err
	}
	if err := p.auditTx(ctx, tx, fleetOrigin, "procurement.request.fulfil", id, detail); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// procurementAuthorized mirrors the statuses fleet's fulfilment gate accepts as
// a finished approval chain.
func procurementAuthorized(status string) bool {
	switch status {
	case "approved for procurement", "approved", "payment authorized", "paid":
		return true
	}
	return false
}

func actorOrFleet(actor string) string {
	if a := strings.TrimSpace(actor); a != "" {
		return a
	}
	return fleetOrigin
}
