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

// Tiered purchase-order approval (plan 2.4, decision D4). A PO of base total T
// needs a signature from every tier in purchase_order_approval_tiers whose
// min_amount is below T, cleared low-to-high by distinct approvers, each
// holding the tier's permission. The PO's creator may not sign. PATCH can no
// longer set Approved or Rejected; these are the only way there.

// POSignature is one tier signature on a purchase order.
type POSignature = models.POSignature

// POApproval is a PO's position in the tiered flow.
type POApproval = models.POApproval

func (p *Procurement) poApprovalTiers(ctx context.Context, q querier) ([]ApprovalTier, error) {
	rows, err := q.Query(ctx, `
		SELECT tier, label, min_amount, max_amount, required_perm
		FROM purchase_order_approval_tiers ORDER BY tier`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApprovalTier
	for rows.Next() {
		var t ApprovalTier
		if err := rows.Scan(&t.Tier, &t.Label, &t.MinAmount, &t.MaxAmount, &t.RequiredPerm); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (p *Procurement) poSignatures(ctx context.Context, q querier, poID string) ([]POSignature, error) {
	rows, err := q.Query(ctx, `
		SELECT tier, actor, decided_at, note FROM purchase_order_approvals
		WHERE po_id = $1 AND decision = 'approved' AND voided_at IS NULL
		ORDER BY tier`, poID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []POSignature{}
	for rows.Next() {
		var s POSignature
		var at time.Time
		if err := rows.Scan(&s.Tier, &s.By, &at, &s.Note); err != nil {
			return nil, err
		}
		s.At = at.UTC().Format(time.RFC3339)
		out = append(out, s)
	}
	return out, rows.Err()
}

// poBaseTotal is the PO total in base currency at its frozen rate (or the
// current one when it was never stamped); bands are in base.
func (p *Procurement) poBaseTotal(ctx context.Context, tx pgx.Tx, poID string, total float64) (float64, error) {
	base, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, money(total), false)
	return moneyFloat(base), err
}

func buildPOApproval(required []ApprovalTier, signed []POSignature, complete bool) *POApproval {
	out := &POApproval{RequiredTiers: []int{}, Signed: signed, Complete: complete}
	for _, t := range required {
		out.RequiredTiers = append(out.RequiredTiers, t.Tier)
	}
	if out.Signed == nil {
		out.Signed = []POSignature{}
	}
	return out
}

func signedTiers(signed []POSignature) []int {
	out := make([]int, 0, len(signed))
	for _, s := range signed {
		out = append(out, s.Tier)
	}
	return out
}

// GetPOApproval returns a PO's tier requirements and signatures.
func (p *Procurement) GetPOApproval(ctx context.Context, poID string) (*POApproval, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var total float64
	var status string
	if err := tx.QueryRow(ctx, `SELECT total, status FROM purchase_orders WHERE id::text = $1`, poID).Scan(&total, &status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	base, err := p.poBaseTotal(ctx, tx, poID, total)
	if err != nil {
		return nil, err
	}
	tiers, err := p.poApprovalTiers(ctx, tx)
	if err != nil {
		return nil, err
	}
	required := requiredTiers(tiers, base)
	signed, err := p.poSignatures(ctx, tx, poID)
	if err != nil {
		return nil, err
	}
	return buildPOApproval(required, signed, poApprovedLike(status)), nil
}

// poApprovedLike reports a status at or past approval.
func poApprovedLike(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "partially received", "received", "closed":
		return true
	}
	return false
}

// lockPOForApproval reads and locks the PO for a decision.
func (p *Procurement) lockPOForApproval(ctx context.Context, tx pgx.Tx, poID string) (status, createdBy, budgetID string, total, spentRecognized float64, committed bool, err error) {
	err = tx.QueryRow(ctx, `
		SELECT status, COALESCE(created_by, ''), COALESCE(budget_id::text, ''), total, spent_recognized, budget_committed
		FROM purchase_orders WHERE id::text = $1 FOR UPDATE`, poID,
	).Scan(&status, &createdBy, &budgetID, &total, &spentRecognized, &committed)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

// ApprovePurchaseOrder records the caller's signature on the lowest unsigned
// required tier and approves the PO once every required tier has signed.
func (p *Procurement) ApprovePurchaseOrder(ctx context.Context, poID, actor string, hasPerm func(string) bool, note string) (*models.Po, *POApproval, error) {
	poID = strings.TrimSpace(poID)
	if poID == "" {
		return nil, nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if hasPerm == nil {
		hasPerm = func(string) bool { return false }
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)

	status, createdBy, _, total, _, _, err := p.lockPOForApproval(ctx, tx, poID)
	if err != nil {
		return nil, nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(status), "pending approval") {
		return nil, nil, fmt.Errorf("%w: purchase order is %s; only a Pending Approval order can be approved", ErrConflict, status)
	}
	if actor, err = p.standInActor(ctx, tx, actor); err != nil {
		return nil, nil, err
	}
	if actorsOverlap(actor, createdBy) {
		return nil, nil, fmt.Errorf("%w: creator cannot approve their own purchase order", ErrForbidden)
	}
	// Before the first signature, so nobody signs an order that then changes.
	if err := requireDelivery(ctx, tx, poID); err != nil {
		return nil, nil, err
	}
	base, err := p.poBaseTotal(ctx, tx, poID, total)
	if err != nil {
		return nil, nil, err
	}
	tiers, err := p.poApprovalTiers(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	required := requiredTiers(tiers, base)
	signed, err := p.poSignatures(ctx, tx, poID)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range signed {
		if actorsOverlap(actor, s.By) {
			return nil, nil, fmt.Errorf("%w: %s has already signed a tier on this purchase order; a different approver is required", ErrForbidden, actor)
		}
	}
	done := signedTiers(signed)
	var next *ApprovalTier
	for i := range required {
		if !containsInt(done, required[i].Tier) {
			next = &required[i]
			break
		}
	}
	finalize := true
	if next != nil {
		if ok, err := p.maySignTier(ctx, tx, tiers, required, next, hasPerm); err != nil {
			return nil, nil, err
		} else if !ok {
			return nil, nil, fmt.Errorf("%w: approving tier %d (%s) requires permission %s", ErrForbidden, next.Tier, next.Label, next.RequiredPerm)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase_order_approvals (po_id, tier, actor, decision, note, actor_name)
			VALUES ($1::uuid, $2, $3, 'approved', $4, $5)`, poID, next.Tier, actor, note, signerName(ctx)); err != nil {
			return nil, nil, err
		}
		done = append(done, next.Tier)
		finalize = allRequiredApproved(required, done)
	} else if !hasPerm(firstPermOr(tiers, "")) && len(tiers) > 0 {
		// No band reached (zero total): any tier-1 holder may approve.
		return nil, nil, fmt.Errorf("%w: approving requires permission %s", ErrForbidden, tiers[0].RequiredPerm)
	}
	detail := "purchase order tier signed"
	if next != nil {
		detail = fmt.Sprintf("tier %d approved", next.Tier)
	}
	if finalize {
		if err := p.assertWithinLimit(ctx, tx, base, BaseCurrency()); err != nil {
			return nil, nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = 'Approved' WHERE id::text = $1`, poID); err != nil {
			return nil, nil, err
		}
		detail += " (purchase order fully approved)"
		if err := p.queueOrderApproved(ctx, tx, poID, actor); err != nil {
			return nil, nil, err
		}
	}
	if err := p.auditTx(ctx, tx, actor, "approve", poID, detail); err != nil {
		return nil, nil, err
	}
	signed, err = p.poSignatures(ctx, tx, poID)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	po, err := p.GetPurchaseOrder(ctx, poID)
	if err != nil {
		return nil, nil, err
	}
	return po, buildPOApproval(required, signed, finalize), nil
}

func firstPermOr(tiers []ApprovalTier, def string) string {
	if len(tiers) == 0 {
		return def
	}
	return tiers[0].RequiredPerm
}

// RejectPurchaseOrder rejects a pending PO. Any holder of a required tier's
// permission may reject; the creator may withdraw their own. The open
// encumbrance is released.
func (p *Procurement) RejectPurchaseOrder(ctx context.Context, poID, actor string, hasPerm func(string) bool, note string) (*models.Po, *POApproval, error) {
	poID = strings.TrimSpace(poID)
	if poID == "" {
		return nil, nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if hasPerm == nil {
		hasPerm = func(string) bool { return false }
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)

	status, createdBy, budgetID, total, spentRecognized, committed, err := p.lockPOForApproval(ctx, tx, poID)
	if err != nil {
		return nil, nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(status), "pending approval") {
		return nil, nil, fmt.Errorf("%w: purchase order is %s; only a Pending Approval order can be rejected", ErrConflict, status)
	}
	base, err := p.poBaseTotal(ctx, tx, poID, total)
	if err != nil {
		return nil, nil, err
	}
	tiers, err := p.poApprovalTiers(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	required := requiredTiers(tiers, base)
	allowed := sameActor(actor, createdBy)
	tier := 0
	check := required
	if len(check) == 0 && len(tiers) > 0 {
		check = tiers[:1]
	}
	for _, t := range check {
		if hasPerm(t.RequiredPerm) {
			allowed = true
			if tier == 0 {
				tier = t.Tier
			}
		}
	}
	if !allowed {
		return nil, nil, fmt.Errorf("%w: rejecting this purchase order requires a purchase-order approval permission", ErrForbidden)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO purchase_order_approvals (po_id, tier, actor, decision, note)
		VALUES ($1::uuid, $2, $3, 'rejected', $4)`, poID, tier, actor, note); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = 'Rejected' WHERE id::text = $1`, poID); err != nil {
		return nil, nil, err
	}
	if committed {
		if err := p.releasePOEncumbrance(ctx, tx, poID, budgetID, money(total), money(spentRecognized)); err != nil {
			return nil, nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET budget_committed = FALSE WHERE id::text = $1`, poID); err != nil {
			return nil, nil, err
		}
	}
	if err := p.auditTx(ctx, tx, actor, "reject", poID, "purchase order rejected: "+note); err != nil {
		return nil, nil, err
	}
	signed, err := p.poSignatures(ctx, tx, poID)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	po, err := p.GetPurchaseOrder(ctx, poID)
	if err != nil {
		return nil, nil, err
	}
	return po, buildPOApproval(required, signed, false), nil
}

// voidPOSignatures clears a PO's live signatures (kept, marked void) when a
// change sends it back for approval.
func voidPOSignatures(ctx context.Context, tx pgx.Tx, poID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE purchase_order_approvals SET voided_at = NOW()
		WHERE po_id::text = $1 AND voided_at IS NULL`, poID)
	return err
}

// poManualTransitions is the PATCH transition table: from (lower-case) → the
// statuses a caller may set by hand. Approved/Rejected come only from the
// approve/reject actions, and receipt statuses are computed from GRNs.
var poManualTransitions = map[string]map[string]bool{
	"":                 {"draft": true, "pending approval": true, "cancelled": true},
	"draft":            {"draft": true, "pending approval": true, "cancelled": true},
	"pending approval": {"draft": true, "pending approval": true, "cancelled": true},
	"rejected":         {"draft": true, "pending approval": true, "cancelled": true},
	"approved":         {"approved": true, "cancelled": true},
}

// poComputedStatuses may not be set by PATCH at all.
var poComputedStatuses = map[string]bool{
	"approved": true, "rejected": true, "received": true, "partially received": true,
}

// ErrPOStatusViaActions is returned for a PATCH that sets an approval or
// receipt status.
var ErrPOStatusViaActions = fmt.Errorf("%w: use the approve/reject actions", ErrInvalidArgument)
