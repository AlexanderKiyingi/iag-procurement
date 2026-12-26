package repo

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/rbac"
)

// DirectApprovalItem is a requisition or purchase order waiting on a plain
// (amount-band) approval that the caller may sign next.
type DirectApprovalItem struct {
	// Kind is "requisition" or "purchase_order".
	Kind      string  `json:"kind"`
	ID        string  `json:"id"`
	DocNo     string  `json:"docNo"`
	Title     string  `json:"title"`
	Dept      string  `json:"dept"`
	Requester string  `json:"requester"`
	Total     float64 `json:"total"`
	Currency  string  `json:"currency"`
	// Tier is the band the caller would sign; 0 when no band applies (a
	// zero-total document), where one sign-off finalises it.
	Tier      int    `json:"tier"`
	TierLabel string `json:"tierLabel"`
	CreatedAt string `json:"createdAt"`
}

// DirectApprovalQueue lists what is waiting on the caller outside the desk
// chains: Pending Approval requisitions not on a desk chain, and Pending
// Approval purchase orders, that the caller may approve next.
//
// It applies the same rules the approve endpoints do, so everything listed can
// be approved by this caller: not the requester (or the order's creator), not
// someone who has already signed a band on it, and holding the permission of
// the lowest band still unsigned. Stand-in signing is not considered here.
func (p *Procurement) DirectApprovalQueue(ctx context.Context, actor string, hasPerm func(string) bool) ([]DirectApprovalItem, error) {
	actor = strings.TrimSpace(actor)
	if hasPerm == nil {
		hasPerm = func(string) bool { return false }
	}
	out := []DirectApprovalItem{}
	if actor == "" {
		return out, nil
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if hasPerm(rbac.ChangeRequisition) { // the approve route's own gate
		reqs, err := p.directRequisitions(ctx, tx, actor, hasPerm)
		if err != nil {
			return nil, err
		}
		out = append(out, reqs...)
	}
	pos, err := p.directPurchaseOrders(ctx, tx, actor, hasPerm)
	if err != nil {
		return nil, err
	}
	return append(out, pos...), nil
}

// nextUnsigned is the lowest required band not yet signed, or nil.
func nextUnsigned(required []ApprovalTier, signed []int) *ApprovalTier {
	for i := range required {
		if !containsInt(signed, required[i].Tier) {
			return &required[i]
		}
	}
	return nil
}

func (p *Procurement) directRequisitions(ctx context.Context, tx pgx.Tx, actor string, hasPerm func(string) bool) ([]DirectApprovalItem, error) {
	tiers, err := p.listApprovalTiersTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT r.id::text, COALESCE(r.doc_no, ''), r.title, COALESCE(r.dept, ''), COALESCE(r.requester, ''),
		       r.total::float8, COALESCE(r.currency, ''), r.created_at,
		       COALESCE(array_agg(a.tier) FILTER (WHERE a.tier IS NOT NULL), '{}'),
		       COALESCE(array_agg(a.actor) FILTER (WHERE a.actor IS NOT NULL), '{}')
		FROM requisitions r
		LEFT JOIN requisition_approvals a ON a.requisition_id = r.id AND a.decision = 'approved'
		WHERE lower(btrim(r.status)) = 'pending approval'
		  AND NOT EXISTS (SELECT 1 FROM requisition_approval_state s WHERE s.requisition_id = r.id)
		GROUP BY r.id
		ORDER BY r.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DirectApprovalItem
	for rows.Next() {
		var it DirectApprovalItem
		var created *time.Time
		var signedTiers []int32
		var signers []string
		if err := rows.Scan(&it.ID, &it.DocNo, &it.Title, &it.Dept, &it.Requester, &it.Total, &it.Currency, &created, &signedTiers, &signers); err != nil {
			return nil, err
		}
		if actorsOverlap(actor, it.Requester) || anyOverlap(actor, signers) {
			continue
		}
		signed := make([]int, len(signedTiers))
		for i, t := range signedTiers {
			signed[i] = int(t)
		}
		next := nextUnsigned(requiredTiers(tiers, it.Total), signed)
		if next != nil {
			if !hasPerm(next.RequiredPerm) {
				continue
			}
			it.Tier, it.TierLabel = next.Tier, next.Label
		}
		it.Kind = "requisition"
		it.CreatedAt = fmtCreated(created)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (p *Procurement) directPurchaseOrders(ctx context.Context, tx pgx.Tx, actor string, hasPerm func(string) bool) ([]DirectApprovalItem, error) {
	tiers, err := p.poApprovalTiers(ctx, tx)
	if err != nil {
		return nil, err
	}
	type poRow struct {
		item      DirectApprovalItem
		createdBy string
	}
	rows, err := tx.Query(ctx, `
		SELECT po.id::text, COALESCE(po.doc_no, ''), COALESCE(po.title, ''), COALESCE(v.name, ''),
		       COALESCE(po.created_by, ''), po.total::float8, COALESCE(po.currency, ''), po.created_at
		FROM purchase_orders po
		LEFT JOIN vendors v ON v.id = po.vendor_id
		WHERE lower(btrim(po.status)) = 'pending approval'
		ORDER BY po.created_at`)
	if err != nil {
		return nil, err
	}
	var list []poRow
	for rows.Next() {
		var r poRow
		var created *time.Time
		var vendor string
		if err := rows.Scan(&r.item.ID, &r.item.DocNo, &r.item.Title, &vendor, &r.createdBy, &r.item.Total, &r.item.Currency, &created); err != nil {
			rows.Close()
			return nil, err
		}
		if strings.TrimSpace(r.item.Title) == "" {
			r.item.Title = vendor
		}
		r.item.Requester = r.createdBy
		r.item.CreatedAt = fmtCreated(created)
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []DirectApprovalItem
	for _, r := range list {
		if actorsOverlap(actor, r.createdBy) {
			continue
		}
		sigs, err := p.poSignatures(ctx, tx, r.item.ID)
		if err != nil {
			return nil, err
		}
		signedBy := false
		for _, s := range sigs {
			if actorsOverlap(actor, s.By) {
				signedBy = true
				break
			}
		}
		if signedBy {
			continue
		}
		base, err := p.poBaseTotal(ctx, tx, r.item.ID, r.item.Total)
		if err != nil {
			return nil, err
		}
		next := nextUnsigned(requiredTiers(tiers, base), signedTiers(sigs))
		if next != nil {
			if !hasPerm(next.RequiredPerm) {
				continue
			}
			r.item.Tier, r.item.TierLabel = next.Tier, next.Label
		} else if len(tiers) > 0 && !hasPerm(firstPermOr(tiers, "")) {
			continue
		}
		r.item.Kind = "purchase_order"
		out = append(out, r.item)
	}
	return out, nil
}

func anyOverlap(actor string, others []string) bool {
	for _, o := range others {
		if actorsOverlap(actor, o) {
			return true
		}
	}
	return false
}

// fmtCreated renders a creation time; old rows may have none.
func fmtCreated(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
