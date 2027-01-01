package repo

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/models"
)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// sameActor reports whether two actor identities refer to the same person, used
// for segregation-of-duties checks. Blank/"unknown" actors never match (we
// can't prove self-approval, so we don't block it).
func sameActor(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" || strings.EqualFold(a, "unknown") {
		return false
	}
	return strings.EqualFold(a, b)
}

// RequireBudget reports whether approvals and PO commitments must hit a real,
// open budget envelope. Default true; PROCUREMENT_REQUIRE_BUDGET=false restores
// the old behaviour of skipping the overspend check when no envelope applies.
func RequireBudget() bool {
	v := strings.TrimSpace(os.Getenv("PROCUREMENT_REQUIRE_BUDGET"))
	return !strings.EqualFold(v, "false") && v != "0"
}

// ErrNoBudgetEnvelope means an approval or PO would reserve spend against no
// envelope (none linked, or the linked one is gone) while RequireBudget is on.
var ErrNoBudgetEnvelope = fmt.Errorf("%w: no budget envelope", ErrInvalidArgument)

// ErrBudgetClosed means the linked envelope's period has been closed; new
// reservations must go to an open envelope.
var ErrBudgetClosed = fmt.Errorf("%w: budget period is closed", ErrInvalidArgument)

// envelopeBalances is a locked envelope's stage balances, in base currency.
type envelopeBalances struct {
	allocated, preCommitted, committed, spent decimal.Decimal
}

// available is the hard-gate headroom: allocated - pre - committed - spent.
func (b envelopeBalances) available() decimal.Decimal {
	return b.allocated.Sub(b.preCommitted).Sub(b.committed).Sub(b.spent)
}

// lockEnvelopeForReservation locks an envelope for a new reservation. found is
// false when budgetID is blank or matches no row; in that case the caller
// skips the guard only if RequireBudget is off (an error is returned when on).
// A closed envelope always refuses.
func (p *Procurement) lockEnvelopeForReservation(ctx context.Context, tx pgx.Tx, budgetID, what string) (envelopeBalances, bool, error) {
	var b envelopeBalances
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" {
		if RequireBudget() {
			return b, false, fmt.Errorf("%w: %s has no budget linked", ErrNoBudgetEnvelope, what)
		}
		log.Printf("procurement: %s has no budget; overspend check skipped (PROCUREMENT_REQUIRE_BUDGET=false)", what)
		return b, false, nil
	}
	var closed bool
	err := tx.QueryRow(ctx, `
		SELECT allocated, pre_committed, committed, spent, period_closed_at IS NOT NULL
		FROM budgets WHERE id = $1 FOR UPDATE`, budgetID,
	).Scan(&b.allocated, &b.preCommitted, &b.committed, &b.spent, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		if RequireBudget() {
			return b, false, fmt.Errorf("%w: %s references budget %s, which does not exist", ErrNoBudgetEnvelope, what, budgetID)
		}
		log.Printf("procurement: %s references missing budget %s; overspend check skipped", what, budgetID)
		return b, false, nil
	}
	if err != nil {
		return b, false, err
	}
	if closed {
		return b, false, fmt.Errorf("%w: %s cannot reserve against budget %s", ErrBudgetClosed, what, budgetID)
	}
	return b, true, nil
}

// applyBudgetCommitment pre-encumbers (on approval) or releases (on rejection)
// the requisition total against its budget exactly once — stage 1 of the
// pre_committed -> committed -> spent lifecycle, tracked by
// requisitions.budget_committed ("pre-encumbered"). Runs inside the caller's
// transaction so the reservation and the status change are atomic. Approval
// refuses when no open envelope applies (unless PROCUREMENT_REQUIRE_BUDGET=false),
// when the currency has no rate to base, or when the envelope would overcommit.
// The base amount is frozen on the requisition at approval so the release
// reverses exactly what was reserved. A rejection releases the pre-encumbrance
// only when it has not already been liquidated by a PO (pre_released), since the
// firm encumbrance then lives on the PO instead.
func (p *Procurement) applyBudgetCommitment(ctx context.Context, tx pgx.Tx, reqID, outcome string, alreadyCommitted, preReleased bool, budgetID string, total decimal.Decimal) error {
	if !total.IsPositive() {
		return nil
	}
	budgetID = strings.TrimSpace(budgetID)
	switch outcome {
	case "approved":
		if alreadyCommitted {
			return nil
		}
		// allocated - pre_committed - committed - spent is the hard gate
		// (finance GET /reports/budget-availability is advisory only).
		// Envelope balances are always in base currency.
		bal, found, err := p.lockEnvelopeForReservation(ctx, tx, budgetID, "requisition "+reqID)
		if err != nil || !found {
			return err
		}
		baseTotal, err := p.stampedBaseAmount(ctx, tx, "requisitions", reqID, total, true)
		if err != nil {
			return err
		}
		// The department's control level decides what an overspend does
		// (budget_levels.go): hard refuses past its tolerance; warn and off
		// let it through and record it.
		dec, err := p.checkBudget(ctx, tx, budgetID, bal, baseTotal)
		if err != nil {
			return err
		}
		if dec.refuse {
			return fmt.Errorf("%w: requisition total %s (base) exceeds remaining budget %s for %s%s",
				ErrInvalidArgument, fmt2(baseTotal), fmt2(bal.available()), budgetID, dec.refusalNote())
		}
		if _, err := tx.Exec(ctx, `
			UPDATE budgets
			SET pre_committed = pre_committed + $2,
			    remaining = allocated - (pre_committed + $2) - committed - spent
			WHERE id = $1`, budgetID, baseTotal); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE requisitions SET budget_committed = TRUE WHERE id = $1`, reqID); err != nil {
			return err
		}
		if err := p.recordOverrun(ctx, tx, "requisition", reqID, docLabelFor(ctx, tx, "requisitions", reqID, "A request"), budgetID, baseTotal, dec); err != nil {
			return err
		}
		return p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID)
	case "rejected":
		if !alreadyCommitted || preReleased {
			// Never pre-encumbered, or already liquidated by a PO: nothing to
			// release here.
			if alreadyCommitted {
				_, err := tx.Exec(ctx, `UPDATE requisitions SET budget_committed = FALSE WHERE id = $1`, reqID)
				return err
			}
			return nil
		}
		if budgetID == "" {
			return nil
		}
		baseTotal, err := p.stampedBaseAmount(ctx, tx, "requisitions", reqID, total, false)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE budgets
			SET pre_committed = GREATEST(pre_committed - $2, 0),
			    remaining = allocated - GREATEST(pre_committed - $2, 0) - committed - spent
			WHERE id = $1`, budgetID, baseTotal); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE requisitions SET budget_committed = FALSE WHERE id = $1`, reqID); err != nil {
			return err
		}
		return p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID)
	}
	return nil
}

// enqueueRequisitionOutcome writes the approval/rejection event into the outbox
// in the caller's transaction, so the cross-service notification commits
// atomically with the status change (or not at all). No-op when the outbox is
// not configured.
//
// Which event depends on where the requisition came from:
//   - a Project Manager material request (pm_kind 'purchase') with a workspace
//     owner → procurement.purchase_requisition.*, keyed on PM's own
//     purchaseRequisitionId, which is what PM's consumer reads;
//   - a PM cash request (pm_kind 'cash') with a workspace owner →
//     procurement.requisition.* carrying PM's id as requisitionId;
//   - a contract-management governance import (pm_kind 'governance') →
//     procurement.governance_requisition.*, keyed on the governance ref, and
//     never procurement.requisition.*;
//   - anything else → procurement.requisition.* with procurement's own id only.
//     PM's id is never put on an event PM cannot route, which used to
//     dead-letter or update the wrong PM row.
func (p *Procurement) enqueueRequisitionOutcome(ctx context.Context, tx pgx.Tx, outcome, reqID, pmReqID, pmOwner, actor, budgetID, reason string) error {
	if p.outbox == nil {
		return nil
	}
	pmReqID, pmOwner = strings.TrimSpace(pmReqID), strings.TrimSpace(pmOwner)
	var kind, docNo string
	if err := tx.QueryRow(ctx, `SELECT pm_kind, COALESCE(doc_no, '') FROM requisitions WHERE id = $1`, reqID).Scan(&kind, &docNo); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if pmReqID != "" {
		kind = pmImportKind(kind, pmReqID, pmOwner)
	} else {
		kind = ""
	}
	if kind == PMKindGovernance {
		// Governance imports report back to contract-management only; PM would
		// dead-letter a procurement.requisition.* carrying no workspace.
		eventType := events.TypeGovernanceRequisitionApproved
		if outcome == "rejected" {
			eventType = events.TypeGovernanceRequisitionRejected
		} else {
			reason = ""
		}
		key, payload, err := events.BuildGovernanceRequisitionOutcome(eventType, pmReqID, reqID, docNo, actor, strings.TrimSpace(reason), budgetID)
		if err != nil {
			return err
		}
		return p.outbox.EnqueueTx(ctx, tx, eventType, key, payload)
	}
	if pmOwner == "" {
		kind = ""
	}
	if kind == PMKindPurchase {
		eventType := events.TypePurchaseRequisitionApproved
		if outcome == "rejected" {
			eventType = events.TypePurchaseRequisitionRejected
		}
		key, payload, err := events.BuildPurchaseRequisitionOutcome(eventType, reqID, pmReqID, pmOwner, actor, budgetID)
		if err != nil {
			return err
		}
		return p.outbox.EnqueueTx(ctx, tx, eventType, key, payload)
	}
	eventType := events.TypeRequisitionApproved
	if outcome == "rejected" {
		eventType = events.TypeRequisitionRejected
	}
	if kind != PMKindCash {
		pmReqID, pmOwner = "", ""
	}
	key, payload, err := events.BuildRequisitionOutcome(eventType, reqID, pmReqID, pmOwner, actor, budgetID)
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, eventType, key, payload)
}

// applyPOEncumbrance books the firm encumbrance for a freshly raised PO — stage
// 2 of the pre_committed -> committed -> spent lifecycle. It liquidates the
// source requisition's pre-encumbrance exactly once (the estimate converts to a
// firm commitment), then adds the PO total to committed under a hard-ceiling
// guard. Idempotent via purchase_orders.budget_committed. Lock order is
// requisition, then budget, matching the global order used elsewhere. Refuses
// with no open envelope (unless PROCUREMENT_REQUIRE_BUDGET=false) and freezes
// the PO's rate to base on first commitment.
func (p *Procurement) applyPOEncumbrance(ctx context.Context, tx pgx.Tx, poID, budgetID, reqID string, poTotal decimal.Decimal) error {
	budgetID = strings.TrimSpace(budgetID)
	if !poTotal.IsPositive() {
		return nil
	}
	// A draft reserves nothing and leaves the requisition's pre-commit alone;
	// the reservation is taken when the order leaves Draft (see UpdatePurchaseOrder).
	var poStatus string
	if err := tx.QueryRow(ctx, `SELECT status FROM purchase_orders WHERE id = $1`, poID).Scan(&poStatus); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(poStatus), "draft") {
		return nil
	}

	// 1) Liquidate the source requisition's pre-encumbrance once. FOR UPDATE on
	// the requisition stops two sibling POs both seeing pre_released=false.
	if rid := strings.TrimSpace(reqID); rid != "" {
		var reqBudget string
		var reqTotal decimal.Decimal
		var reqPre, reqReleased bool
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(budget_id::text, ''), total, budget_committed, pre_released
			FROM requisitions WHERE id = $1 FOR UPDATE`, rid,
		).Scan(&reqBudget, &reqTotal, &reqPre, &reqReleased)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && reqPre && !reqReleased && strings.TrimSpace(reqBudget) != "" && reqTotal.IsPositive() {
			baseReq, err := p.stampedBaseAmount(ctx, tx, "requisitions", rid, reqTotal, false)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE budgets
				SET pre_committed = GREATEST(pre_committed - $2, 0),
				    remaining = allocated - GREATEST(pre_committed - $2, 0) - committed - spent
				WHERE id = $1`, reqBudget, baseReq); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE requisitions SET pre_released = TRUE WHERE id = $1`, rid); err != nil {
				return err
			}
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, reqBudget); err != nil {
				return err
			}
		}
	}

	// 2) Add the firm encumbrance with a hard-ceiling guard: committed + spent +
	// every OTHER document's pre-commit may not exceed allocated. The source
	// requisition's own pre-commit was liquidated in step 1, so only it is
	// netted out; ignoring the rest let a PO consume headroom already promised
	// to approved requisitions and drive remaining negative. Base currency.
	bal, found, err := p.lockEnvelopeForReservation(ctx, tx, budgetID, "purchase order "+poID)
	if err != nil || !found {
		return err
	}
	basePO, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, poTotal, true)
	if err != nil {
		return err
	}
	dec, err := p.checkBudget(ctx, tx, budgetID, bal, basePO)
	if err != nil {
		return err
	}
	if dec.refuse {
		return fmt.Errorf("%w: purchase order total %s (base) would exceed budget %s (committed %s, spent %s, pre-committed by other documents %s, allocated %s)%s",
			ErrInvalidArgument, fmt2(basePO), budgetID, fmt2(bal.committed), fmt2(bal.spent), fmt2(bal.preCommitted), fmt2(bal.allocated), dec.refusalNote())
	}
	if _, err := tx.Exec(ctx, `
		UPDATE budgets
		SET committed = committed + $2,
		    remaining = allocated - pre_committed - (committed + $2) - spent
		WHERE id = $1`, budgetID, basePO); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET budget_committed = TRUE WHERE id = $1`, poID); err != nil {
		return err
	}
	if err := p.recordOverrun(ctx, tx, "purchase_order", poID, docLabelFor(ctx, tx, "purchase_orders", poID, "An order"), budgetID, basePO, dec); err != nil {
		return err
	}
	return p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID)
}

// restoreRequisitionPreCommit undoes applyPOEncumbrance's conversion of the
// requisition's pre-commit when a PO goes back to Draft: the frozen base amount
// is reserved again and pre_released cleared, so the requisition holds its
// estimate until an order is submitted again. It does nothing when the
// requisition never pre-committed, when its pre-commit was never converted, or
// when another live order of the same requisition still carries the
// conversion (that order's commitment stands in for it).
func (p *Procurement) restoreRequisitionPreCommit(ctx context.Context, tx pgx.Tx, poID, reqID string) error {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return nil
	}
	var reqBudget string
	var reqTotal decimal.Decimal
	var reqPre, reqReleased bool
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(budget_id::text, ''), total, budget_committed, pre_released
		FROM requisitions WHERE id = $1 FOR UPDATE`, reqID,
	).Scan(&reqBudget, &reqTotal, &reqPre, &reqReleased)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !reqPre || !reqReleased || strings.TrimSpace(reqBudget) == "" || !reqTotal.IsPositive() {
		return nil
	}
	var others bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM purchase_orders WHERE requisition_id = $1 AND id <> $2 AND budget_committed)`,
		reqID, poID).Scan(&others); err != nil {
		return err
	}
	if others {
		return nil
	}
	baseReq, err := p.stampedBaseAmount(ctx, tx, "requisitions", reqID, reqTotal, false)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE budgets
		SET pre_committed = pre_committed + $2,
		    remaining = allocated - (pre_committed + $2) - committed - spent
		WHERE id = $1`, reqBudget, baseReq); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE requisitions SET pre_released = FALSE WHERE id = $1`, reqID); err != nil {
		return err
	}
	return p.enqueueBudgetCommitmentSnapshot(ctx, tx, reqBudget)
}

// releasePOReservation gives back everything a PO holds when it returns to
// Draft: the unreceived part of its commitment, and the requisition's
// pre-commit if this order had converted it. Idempotent on budget_committed.
func (p *Procurement) releasePOReservation(ctx context.Context, tx pgx.Tx, poID, budgetID, reqID string, total, spentRecognized decimal.Decimal) error {
	if err := p.releasePOEncumbrance(ctx, tx, poID, budgetID, total, spentRecognized); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET budget_committed = FALSE WHERE id = $1`, poID); err != nil {
		return err
	}
	return p.restoreRequisitionPreCommit(ctx, tx, poID, reqID)
}

// releasePOEncumbrance reverses the open (un-received) portion of a PO's firm
// encumbrance back to the budget — used on PO reject/cancel/delete. The already
// recognized spend (spent_recognized) stays booked. Idempotent: callers gate on
// budget_committed and flip it false. Returns nil when there is nothing to release.
func (p *Procurement) releasePOEncumbrance(ctx context.Context, tx pgx.Tx, poID, budgetID string, poTotal, spentRecognized decimal.Decimal) error {
	budgetID = strings.TrimSpace(budgetID)
	baseTotal, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, poTotal, false)
	if err != nil {
		return err
	}
	baseSpent, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, spentRecognized, false)
	if err != nil {
		return err
	}
	open := baseTotal.Sub(baseSpent)
	if budgetID == "" || !open.IsPositive() {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE budgets
		SET committed = GREATEST(committed - $2, 0),
		    remaining = allocated - pre_committed - GREATEST(committed - $2, 0) - spent
		WHERE id = $1`, budgetID, open); err != nil {
		return err
	}
	return p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID)
}

// poPreApprovalStatuses are the PO states from which goods may not yet be
// received (the PO has not cleared approval).
var poPreApprovalStatuses = map[string]bool{
	"draft":            true,
	"pending approval": true,
	"rejected":         true,
	"cancelled":        true,
}

// assertPOReceivable rejects a goods receipt against a PO that has not cleared
// approval, enforcing "only approved POs proceed downstream". A blank or unknown
// PO reference is left to the FK / three-way match to handle.
func (p *Procurement) assertPOReceivable(ctx context.Context, tx pgx.Tx, poID string) error {
	poID = strings.TrimSpace(poID)
	if poID == "" {
		return nil
	}
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM purchase_orders WHERE id = $1`, poID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if poPreApprovalStatuses[strings.ToLower(strings.TrimSpace(status))] {
		return fmt.Errorf("%w: cannot receive against PO %s in status %q (must be approved)", ErrInvalidArgument, poID, status)
	}
	return nil
}

// recognizePOSpendOnReceipt is stage 3: it converts a PO's firm encumbrance to
// actual spend proportionally as goods are received, and reverses that on
// un-post/delete. Runs in the GRN-write tx with PO-then-budget lock order.
//
//   - GRN becomes "Posted" (not yet recognized): recognize amt = min(received
//     value, PO open), where received value = sum(qty*unit_price) over grn_lines
//     (or the full PO remaining when the GRN had no lines: it then receives everything
//     still open). committed -= amt; spent += amt; po.spent_recognized += amt;
//     store the amount on the GRN for later reversal.
//   - GRN leaves "Posted" while previously recognized (un-post/delete): reverse
//     the stored recognized_amount exactly.
//
// No-op without a PO/budget. Idempotent via grns.budget_recognized.
func (p *Procurement) recognizePOSpendOnReceipt(ctx context.Context, tx pgx.Tx, g *models.Grn) error {
	if g == nil {
		return nil
	}
	posted := grnPosted(g.Status)
	if !posted {
		// Un-posting or deleting a receipt reverses what it did; goods that went
		// back to the supplier depend on it.
		if err := assertNoReturns(ctx, tx, g.ID); err != nil {
			return err
		}
	}

	var alreadyRecognized, qtyApplied bool
	var recognizedAmount decimal.Decimal
	if err := tx.QueryRow(ctx, `
		SELECT budget_recognized, recognized_amount, received_qty_applied FROM grns WHERE id = $1 FOR UPDATE`, g.ID,
	).Scan(&alreadyRecognized, &recognizedAmount, &qtyApplied); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}

	poID := ""
	if g.PoID != nil {
		poID = strings.TrimSpace(*g.PoID)
	}

	switch {
	case posted && !alreadyRecognized:
		if poID == "" {
			return nil // no PO to recognize against; re-evaluated if a PO is added later
		}
		var budgetID string
		var total, spentRecognized decimal.Decimal
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(budget_id::text, ''), total, spent_recognized
			FROM purchase_orders WHERE id = $1 FOR UPDATE`, poID,
		).Scan(&budgetID, &total, &spentRecognized)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Checked again here, under the PO lock: a receipt drafted while the
		// order was approved may be posted after it was reopened or cancelled.
		if err := p.assertPOReceivable(ctx, tx, poID); err != nil {
			return err
		}
		if err := assertGrnSupplier(ctx, tx, poID, g.VendorID); err != nil {
			return err
		}
		wholeOrder, err := p.settleGrnLines(ctx, tx, g.ID, poID, true)
		if err != nil {
			return err
		}
		if err := assertServiceAccepted(ctx, tx, g.ID); err != nil {
			return err
		}
		open := decimal.Max(total.Sub(spentRecognized), decimal.Zero)
		receivedValue := open
		if !wholeOrder {
			if err := tx.QueryRow(ctx, `
				SELECT COALESCE(SUM(qty * unit_price), 0)::numeric FROM grn_lines WHERE grn_id = $1`, g.ID,
			).Scan(&receivedValue); err != nil {
				return err
			}
		}
		amt := decimal.Min(receivedValue, open)
		if strings.TrimSpace(budgetID) != "" && amt.IsPositive() {
			baseAmt, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, amt, false)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE budgets
				SET spent = spent + $2,
				    committed = GREATEST(committed - $2, 0),
				    remaining = allocated - pre_committed - GREATEST(committed - $2, 0) - (spent + $2)
				WHERE id = $1`, budgetID, baseAmt); err != nil {
				return err
			}
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET spent_recognized = spent_recognized + $2 WHERE id = $1`, poID, amt); err != nil {
			return err
		}
		if err := p.applyReceivedQty(ctx, tx, g.ID, poID, +1); err != nil {
			return err
		}
		if err := p.recomputePOReceiptStatus(ctx, tx, poID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE grns SET budget_recognized = TRUE, recognized_amount = $2, received_qty_applied = TRUE WHERE id = $1`, g.ID, amt)
		return err

	case !posted && alreadyRecognized:
		amt := recognizedAmount
		if poID != "" && amt.IsPositive() {
			var budgetID string
			err := tx.QueryRow(ctx, `SELECT COALESCE(budget_id::text, '') FROM purchase_orders WHERE id = $1 FOR UPDATE`, poID).Scan(&budgetID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				if strings.TrimSpace(budgetID) != "" {
					baseAmt, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, amt, false)
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `
						UPDATE budgets
						SET spent = GREATEST(spent - $2, 0),
						    committed = committed + $2,
						    remaining = allocated - pre_committed - (committed + $2) - GREATEST(spent - $2, 0)
						WHERE id = $1`, budgetID, baseAmt); err != nil {
						return err
					}
					if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET spent_recognized = GREATEST(spent_recognized - $2, 0) WHERE id = $1`, poID, amt); err != nil {
					return err
				}
			}
		}
		if poID != "" && qtyApplied {
			if err := p.applyReceivedQty(ctx, tx, g.ID, poID, -1); err != nil {
				return err
			}
			if err := p.recomputePOReceiptStatus(ctx, tx, poID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE grns SET budget_recognized = FALSE, recognized_amount = 0, received_qty_applied = FALSE WHERE id = $1`, g.ID)
		return err
	}
	return nil
}

// applyReceivedQty adds (sign=+1) or reverses (sign=-1) a GRN's received line
// quantities onto the matching PO lines, so a PO carries a running received_qty
// per line. A posted line names its PO line; only lines received before
// migration 057 fall back to the item, which is how they were added.
// received_qty is floored at 0 on reversal.
func (p *Procurement) applyReceivedQty(ctx context.Context, tx pgx.Tx, grnID, poID string, sign int) error {
	if strings.TrimSpace(poID) == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE po_lines pl
		SET received_qty = GREATEST(pl.received_qty + ($3 * gl.qty), 0)
		FROM (
			SELECT pl2.id, SUM(g.qty) AS qty
			FROM grn_lines g
			JOIN po_lines pl2 ON pl2.po_id = $2
			                 AND (pl2.id = g.po_line_id OR (g.po_line_id IS NULL AND pl2.item_id = g.item_id))
			WHERE g.grn_id = $1 GROUP BY pl2.id
		) gl
		WHERE pl.id = gl.id`,
		grnID, poID, sign)
	return err
}

// recomputePOReceiptStatus sets the PO's status from its line receipts: fully
// received → "Received", partially → "Partially Received", none → "Approved"
// (the receivable baseline). Leaves POs with no lines untouched, and never
// overrides a terminal cancelled/rejected state.
func (p *Procurement) recomputePOReceiptStatus(ctx context.Context, tx pgx.Tx, poID string) error {
	if strings.TrimSpace(poID) == "" {
		return nil
	}
	var lineCount, fullyReceived int
	var anyReceived bool
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE received_qty >= qty - closed_qty),
		       COALESCE(BOOL_OR(received_qty > 0), FALSE)
		FROM po_lines WHERE po_id = $1`, poID,
	).Scan(&lineCount, &fullyReceived, &anyReceived); err != nil {
		return err
	}
	if lineCount == 0 {
		return nil
	}
	next := "Approved"
	switch {
	case fullyReceived == lineCount:
		next = "Received"
	case anyReceived:
		next = "Partially Received"
	}
	_, err := tx.Exec(ctx, `
		UPDATE purchase_orders SET status = $2
		WHERE id = $1 AND lower(status) NOT IN ('cancelled','rejected','draft','pending approval')`,
		poID, next)
	return err
}

// enqueueGrnPosted writes procurement.grn.posted into the outbox in the GRN
// write transaction when the receipt reaches "Posted". The lines and quantity
// are this GRN's own received lines (falling back to the PO lines only for a
// legacy receipt recorded with no lines), so warehouse drafts an intake for what
// actually arrived and finance accrues and matches the received quantity. It
// also carries the PO currency and the cost centre. No-op when the outbox is
// not configured or the GRN is not yet posted.
func (p *Procurement) enqueueGrnPosted(ctx context.Context, tx pgx.Tx, g *models.Grn) error {
	if p.outbox == nil || g == nil || !grnPosted(g.Status) {
		return nil
	}
	poID := ""
	if g.PoID != nil {
		poID = strings.TrimSpace(*g.PoID)
	}
	scanLines := func(sql string, arg string) ([]events.GrnPostedLine, error) {
		rows, err := tx.Query(ctx, sql, arg)
		if err != nil {
			return nil, err
		}
		var out []events.GrnPostedLine
		for rows.Next() {
			var l events.GrnPostedLine
			if err := rows.Scan(&l.FinanceItemID, &l.SKU, &l.Qty, &l.UOM, &l.UnitPrice, &l.PoLineID, &l.Stockable); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, l)
		}
		err = rows.Err()
		rows.Close() // must close before the next query on this tx connection
		return out, err
	}
	lines, err := scanLines(`
		SELECT COALESCE(i.finance_item_id::text, ''), i.sku, gl.qty, i.uom, COALESCE(gl.unit_price, 0), COALESCE(gl.po_line_id, 0), i.stockable
		FROM grn_lines gl
		JOIN items i ON i.id = gl.item_id
		WHERE gl.grn_id = $1
		ORDER BY gl.id`, g.ID)
	if err != nil {
		return err
	}
	services, err := grnServices(ctx, tx, g.ID)
	if err != nil {
		return err
	}
	if len(lines) == 0 && len(services) == 0 && poID != "" {
		// Legacy receipt with no lines: it recognises the whole PO remainder, so
		// the PO lines are the best description of what it received.
		if lines, err = scanLines(`
			SELECT COALESCE(i.finance_item_id::text, ''), i.sku, pl.qty, i.uom, COALESCE(pl.unit_price, 0), pl.id, NULL::boolean
			FROM po_lines pl
			JOIN items i ON i.id = pl.item_id
			WHERE pl.po_id = $1
			ORDER BY pl.id`, poID); err != nil {
			return err
		}
	}
	var quantity float64
	for _, l := range lines {
		quantity += l.Qty
	}
	for _, l := range services {
		quantity += l.Qty
	}
	// Monetary value of the received lines, split into the part that capitalises
	// into stock and the part that is period expense. Finance books the GR/IR
	// accrual from these — and this is the only posting the delivery gets, so
	// getting the split right here is the difference between an inventory
	// balance and an expense. A service is always expense.
	var receivedValue, inventoryValue float64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(gl.qty * gl.unit_price), 0),
		       COALESCE(SUM(gl.qty * gl.unit_price) FILTER (WHERE i.stockable), 0)
		FROM grn_lines gl
		LEFT JOIN items i ON i.id = gl.item_id
		WHERE gl.grn_id = $1`, g.ID,
	).Scan(&receivedValue, &inventoryValue); err != nil {
		return err
	}
	valueStr, inventoryStr := "", ""
	if receivedValue > 0 {
		valueStr = fmt.Sprintf("%.2f", receivedValue)
		inventoryStr = fmt.Sprintf("%.2f", inventoryValue)
	}
	currency, dept, fxRate := BaseCurrency(), "", ""
	if poID != "" {
		var poCurrency string
		var stamped *decimal.Decimal
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(po.currency, ''),
			       COALESCE(NULLIF(btrim(r.dept), ''), NULLIF(btrim(b.dept), ''), ''),
			       CASE WHEN po.fx_rate_stamped_at IS NOT NULL AND po.fx_rate_to_base > 0 THEN po.fx_rate_to_base END
			FROM purchase_orders po
			LEFT JOIN requisitions r ON r.id = po.requisition_id
			LEFT JOIN budgets b ON b.id = po.budget_id
			WHERE po.id = $1`, poID).Scan(&poCurrency, &dept, &stamped)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		currency = currencyOrBase(poCurrency)
		rate, err := p.orderRate(ctx, tx, currency, stamped)
		if err != nil {
			return err
		}
		if currency != BaseCurrency() && rate.IsPositive() {
			fxRate = rate.String()
		}
	}
	qtyStr := ""
	if quantity > 0 {
		qtyStr = strconv.FormatFloat(quantity, 'f', -1, 64)
	}
	key, payload, err := events.BuildGrnPosted(events.GrnPosted{
		GrnID: g.ID, PoID: poID, VendorID: g.VendorID, ReceivedBy: g.ReceivedBy,
		ReceivedValue: valueStr, InventoryValue: inventoryStr,
		Currency: currency, FXRateToBase: fxRate, Dept: CanonicalDeptCode(dept), Quantity: qtyStr,
		Lines: lines, Services: services,
	})
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeGrnPosted, key, payload)
}
