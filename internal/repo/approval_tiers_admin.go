package repo

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Approval tier matrices are data, not code: requisition_approval_tiers (018)
// and purchase_order_approval_tiers (040). These helpers let an administrator
// read and re-cut them at runtime (PUT /admin/approval-tiers/:kind) instead of
// editing SQL.

// tierTables maps the public kind to its table. A fixed whitelist: the table
// name is interpolated into SQL.
var tierTables = map[string]string{
	"requisition":    "requisition_approval_tiers",
	"purchase-order": "purchase_order_approval_tiers",
}

// TierKinds lists the matrices ReplaceApprovalTiers accepts.
func TierKinds() []string { return []string{"requisition", "purchase-order"} }

// ListApprovalTiersFor returns one matrix ordered by tier.
func (p *Procurement) ListApprovalTiersFor(ctx context.Context, kind string) ([]ApprovalTier, error) {
	table, ok := tierTables[kind]
	if !ok {
		return nil, fmt.Errorf("%w: unknown approval tier kind %q (want %s)", ErrInvalidArgument, kind, strings.Join(TierKinds(), " or "))
	}
	rows, err := p.pool.Query(ctx, `SELECT tier, label, min_amount, max_amount, required_perm FROM `+table+` ORDER BY tier`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ApprovalTier{}
	for rows.Next() {
		var t ApprovalTier
		if err := rows.Scan(&t.Tier, &t.Label, &t.MinAmount, &t.MaxAmount, &t.RequiredPerm); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// NormalizeApprovalTiers validates a matrix and derives its ceilings. Tiers are
// renumbered 1..n in order of their lower bound, the first band must start at
// 0, lower bounds must strictly increase, and each band's ceiling is the next
// band's floor (the last is open-ended) — so the bands always tile the amount
// line with no gaps or overlaps, whatever ceilings the caller sent.
func NormalizeApprovalTiers(in []ApprovalTier) ([]ApprovalTier, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("%w: at least one tier is required", ErrInvalidArgument)
	}
	tiers := append([]ApprovalTier(nil), in...)
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].MinAmount < tiers[j].MinAmount })
	if tiers[0].MinAmount != 0 {
		return nil, fmt.Errorf("%w: the first tier must start at 0", ErrInvalidArgument)
	}
	for i := range tiers {
		tiers[i].Tier = i + 1
		tiers[i].Label = strings.TrimSpace(tiers[i].Label)
		tiers[i].RequiredPerm = strings.TrimSpace(tiers[i].RequiredPerm)
		if tiers[i].MinAmount < 0 {
			return nil, fmt.Errorf("%w: tier %d has a negative lower bound", ErrInvalidArgument, i+1)
		}
		if i > 0 && tiers[i].MinAmount <= tiers[i-1].MinAmount {
			return nil, fmt.Errorf("%w: tiers %d and %d share the lower bound %.2f", ErrInvalidArgument, i, i+1, tiers[i].MinAmount)
		}
		if tiers[i].RequiredPerm == "" {
			return nil, fmt.Errorf("%w: tier %d needs a requiredPerm", ErrInvalidArgument, i+1)
		}
		if tiers[i].Label == "" {
			tiers[i].Label = fmt.Sprintf("Tier %d", i+1)
		}
	}
	for i := range tiers {
		if i+1 < len(tiers) {
			ceil := tiers[i+1].MinAmount
			tiers[i].MaxAmount = &ceil
		} else {
			tiers[i].MaxAmount = nil
		}
	}
	return tiers, nil
}

// ReplaceApprovalTiers rewrites one matrix atomically. Signatures already
// recorded stay valid; documents still pending are routed on the new bands
// from their next approval.
func (p *Procurement) ReplaceApprovalTiers(ctx context.Context, kind string, in []ApprovalTier) ([]ApprovalTier, error) {
	table, ok := tierTables[kind]
	if !ok {
		return nil, fmt.Errorf("%w: unknown approval tier kind %q (want %s)", ErrInvalidArgument, kind, strings.Join(TierKinds(), " or "))
	}
	tiers, err := NormalizeApprovalTiers(in)
	if err != nil {
		return nil, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM `+table); err != nil {
		return nil, err
	}
	for _, t := range tiers {
		if _, err := tx.Exec(ctx, `INSERT INTO `+table+` (tier, label, min_amount, max_amount, required_perm) VALUES ($1,$2,$3,$4,$5)`,
			t.Tier, t.Label, t.MinAmount, t.MaxAmount, t.RequiredPerm); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return tiers, nil
}

// POApprovalPerms is every permission that signs some PO tier — the route gate
// for approve/reject, read from the matrix so a tier added there is honoured.
func (p *Procurement) POApprovalPerms(ctx context.Context) ([]string, error) {
	tiers, err := p.ListApprovalTiersFor(ctx, "purchase-order")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, t := range tiers {
		if t.RequiredPerm != "" && !seen[t.RequiredPerm] {
			seen[t.RequiredPerm] = true
			out = append(out, t.RequiredPerm)
		}
	}
	return out, nil
}
