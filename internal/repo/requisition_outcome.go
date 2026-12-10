package repo

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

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

// envelopeBalances is a locked envelope's stage balances.
type envelopeBalances struct {
	allocated, preCommitted, committed, spent float64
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
func (p *Procurement) applyBudgetCommitment(ctx context.Context, tx pgx.Tx, reqID, outcome string, alreadyCommitted, preReleased bool, budgetID string, total float64) error {
	if total <= 0 {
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
		available := bal.allocated - bal.preCommitted - bal.committed - bal.spent
		if baseTotal-available > 0.005 {
			return fmt.Errorf("%w: requisition total %.2f (base) exceeds remaining budget %.2f for %s",
				ErrInvalidArgument, baseTotal, available, budgetID)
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
func (p *Procurement) applyPOEncumbrance(ctx context.Context, tx pgx.Tx, poID, budgetID, reqID string, poTotal float64) error {
	budgetID = strings.TrimSpace(budgetID)
	if poTotal <= 0 {
		return nil
	}

	// 1) Liquidate the source requisition's pre-encumbrance once. FOR UPDATE on
	// the requisition stops two sibling POs both seeing pre_released=false.
	if rid := strings.TrimSpace(reqID); rid != "" {
		var reqBudget string
		var reqTotal float64
		var reqPre, reqReleased bool
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(budget_id::text, ''), total, budget_committed, pre_released
			FROM requisitions WHERE id = $1 FOR UPDATE`, rid,
		).Scan(&reqBudget, &reqTotal, &reqPre, &reqReleased)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && reqPre && !reqReleased && strings.TrimSpace(reqBudget) != "" && reqTotal > 0 {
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
	if bal.committed+basePO+bal.spent+bal.preCommitted-bal.allocated > 0.005 {
		return fmt.Errorf("%w: purchase order total %.2f (base) would exceed budget %s (committed %.2f, spent %.2f, pre-committed by other documents %.2f, allocated %.2f)",
			ErrInvalidArgument, basePO, budgetID, bal.committed, bal.spent, bal.preCommitted, bal.allocated)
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
	return p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID)
}

// releasePOEncumbrance reverses the open (un-received) portion of a PO's firm
// encumbrance back to the budget — used on PO reject/cancel/delete. The already
// recognized spend (spent_recognized) stays booked. Idempotent: callers gate on
// budget_committed and flip it false. Returns nil when there is nothing to release.
func (p *Procurement) releasePOEncumbrance(ctx context.Context, tx pgx.Tx, poID, budgetID string, poTotal, spentRecognized float64) error {
	budgetID = strings.TrimSpace(budgetID)
	baseTotal, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, poTotal, false)
	if err != nil {
		return err
	}
	baseSpent, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, spentRecognized, false)
	if err != nil {
		return err
	}
	open := baseTotal - baseSpent
	if budgetID == "" || open <= 0 {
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
//     (or the full PO remaining when the GRN has no lines, preserving legacy
//     behavior). committed -= amt; spent += amt; po.spent_recognized += amt;
//     store the amount on the GRN for later reversal.
//   - GRN leaves "Posted" while previously recognized (un-post/delete): reverse
//     the stored recognized_amount exactly.
//
// No-op without a PO/budget. Idempotent via grns.budget_recognized.
func (p *Procurement) recognizePOSpendOnReceipt(ctx context.Context, tx pgx.Tx, g *models.Grn) error {
	if g == nil {
		return nil
	}
	posted := strings.TrimSpace(g.Status) == "Posted"

	var alreadyRecognized bool
	var recognizedAmount float64
	if err := tx.QueryRow(ctx, `
		SELECT budget_recognized, recognized_amount FROM grns WHERE id = $1 FOR UPDATE`, g.ID,
	).Scan(&alreadyRecognized, &recognizedAmount); err != nil {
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
		var total, spentRecognized float64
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
		open := total - spentRecognized
		if open <= 0 {
			// Fully recognized already; mark this GRN so it isn't re-evaluated.
			_, err := tx.Exec(ctx, `UPDATE grns SET budget_recognized = TRUE, recognized_amount = 0 WHERE id = $1`, g.ID)
			return err
		}
		var receivedValue float64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(qty * unit_price), 0) FROM grn_lines WHERE grn_id = $1`, g.ID,
		).Scan(&receivedValue); err != nil {
			return err
		}
		if receivedValue <= 0 {
			receivedValue = open // no lines: recognize the full remaining (legacy behavior)
		}
		amt := receivedValue
		if amt > open {
			amt = open
		}
		if strings.TrimSpace(budgetID) != "" && amt > 0 {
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
		_, err = tx.Exec(ctx, `UPDATE grns SET budget_recognized = TRUE, recognized_amount = $2 WHERE id = $1`, g.ID, amt)
		return err

	case !posted && alreadyRecognized:
		amt := recognizedAmount
		if poID != "" && amt > 0 {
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
			if err := p.applyReceivedQty(ctx, tx, g.ID, poID, -1); err != nil {
				return err
			}
			if err := p.recomputePOReceiptStatus(ctx, tx, poID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE grns SET budget_recognized = FALSE, recognized_amount = 0 WHERE id = $1`, g.ID)
		return err
	}
	return nil
}

// applyReceivedQty adds (sign=+1) or reverses (sign=-1) a GRN's received line
// quantities onto the matching PO lines, so a PO carries a running received_qty
// per line. Matched by item_id; GRN lines for items not on the PO are ignored.
// received_qty is floored at 0 on reversal.
func (p *Procurement) applyReceivedQty(ctx context.Context, tx pgx.Tx, grnID, poID string, sign int) error {
	if strings.TrimSpace(poID) == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE po_lines pl
		SET received_qty = GREATEST(pl.received_qty + ($3 * gl.qty), 0)
		FROM (SELECT item_id, SUM(qty) AS qty FROM grn_lines WHERE grn_id = $1 GROUP BY item_id) gl
		WHERE pl.po_id = $2 AND pl.item_id = gl.item_id`,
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
		       COUNT(*) FILTER (WHERE received_qty >= qty),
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

// enqueueInvoiceReceived writes procurement.invoice.received into the outbox in
// the invoice-insert transaction, so iag-finance's AP item commits atomically
// with the invoice (or not at all). No-op when the outbox is not configured.
func (p *Procurement) enqueueInvoiceReceived(ctx context.Context, tx pgx.Tx, inv *models.Invoice) error {
	if p.outbox == nil || inv == nil {
		return nil
	}
	docRef := inv.ID
	if inv.InvoiceNo != nil && strings.TrimSpace(*inv.InvoiceNo) != "" {
		docRef = strings.TrimSpace(*inv.InvoiceNo)
	}
	currency := inv.Currency
	if currency == "" {
		currency = "UGX"
	}
	var due *time.Time
	if inv.InvoiceDate != "" {
		if t, err := time.Parse("2006-01-02", inv.InvoiceDate); err == nil {
			due = &t
		}
	}
	poRef := ""
	if inv.PoID != nil {
		poRef = strings.TrimSpace(*inv.PoID)
	}
	key, payload, err := events.BuildInvoiceReceived(docRef, inv.VendorID, fmt.Sprintf("%.2f", inv.Amount), currency, poRef, due)
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeInvoiceReceived, key, payload)
}

// enqueueGrnPosted writes procurement.grn.posted into the outbox in the GRN
// write transaction when the receipt reaches "Posted". The lines and quantity
// are this GRN's own received lines (falling back to the PO lines only for a
// legacy receipt recorded with no lines), so warehouse drafts an intake for what
// actually arrived and finance accrues and matches the received quantity. It
// also carries the PO currency and the cost centre. No-op when the outbox is
// not configured or the GRN is not yet posted.
func (p *Procurement) enqueueGrnPosted(ctx context.Context, tx pgx.Tx, g *models.Grn) error {
	if p.outbox == nil || g == nil || strings.TrimSpace(g.Status) != "Posted" {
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
			if err := rows.Scan(&l.SKU, &l.Qty, &l.UOM, &l.UnitPrice); err != nil {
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
		SELECT i.sku, gl.qty, i.uom, COALESCE(gl.unit_price, 0)
		FROM grn_lines gl
		JOIN items i ON i.id = gl.item_id
		WHERE gl.grn_id = $1
		ORDER BY gl.id`, g.ID)
	if err != nil {
		return err
	}
	if len(lines) == 0 && poID != "" {
		// Legacy receipt with no lines: it recognises the whole PO remainder, so
		// the PO lines are the best description of what it received.
		if lines, err = scanLines(`
			SELECT i.sku, pl.qty, i.uom, COALESCE(pl.unit_price, 0)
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
	// Monetary value of the received lines, split into the part that capitalises
	// into stock and the part that is period expense. Finance books the GR/IR
	// accrual from these — and this is the only posting the delivery gets, so
	// getting the split right here is the difference between an inventory
	// balance and an expense.
	var receivedValue, inventoryValue float64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(gl.qty * gl.unit_price), 0),
		       COALESCE(SUM(gl.qty * gl.unit_price) FILTER (WHERE i.stockable), 0)
		FROM grn_lines gl
		JOIN items i ON i.id = gl.item_id
		WHERE gl.grn_id = $1`, g.ID,
	).Scan(&receivedValue, &inventoryValue); err != nil {
		return err
	}
	valueStr, inventoryStr := "", ""
	if receivedValue > 0 {
		valueStr = fmt.Sprintf("%.2f", receivedValue)
		inventoryStr = fmt.Sprintf("%.2f", inventoryValue)
	}
	currency, dept := BaseCurrency(), ""
	if poID != "" {
		var poCurrency string
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(po.currency, ''),
			       COALESCE(NULLIF(btrim(r.dept), ''), NULLIF(btrim(b.dept), ''), '')
			FROM purchase_orders po
			LEFT JOIN requisitions r ON r.id = po.requisition_id
			LEFT JOIN budgets b ON b.id = po.budget_id
			WHERE po.id = $1`, poID).Scan(&poCurrency, &dept)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		currency = currencyOrBase(poCurrency)
	}
	qtyStr := ""
	if quantity > 0 {
		qtyStr = strconv.FormatFloat(quantity, 'f', -1, 64)
	}
	key, payload, err := events.BuildGrnPosted(events.GrnPosted{
		GrnID: g.ID, PoID: poID, VendorID: g.VendorID, ReceivedBy: g.ReceivedBy,
		ReceivedValue: valueStr, InventoryValue: inventoryStr,
		Currency: currency, Dept: CanonicalDeptCode(dept), Quantity: qtyStr,
		Lines: lines,
	})
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeGrnPosted, key, payload)
}
