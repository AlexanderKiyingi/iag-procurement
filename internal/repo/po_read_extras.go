package repo

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// fxRateToBaseQ is lookupFXRateToBase over any querier (pool or tx).
func fxRateToBaseQ(ctx context.Context, q querier, currency string) (float64, bool, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	base := BaseCurrency()
	if currency == "" || currency == base {
		return 1, true, nil
	}
	var rate float64
	err := q.QueryRow(ctx, `
		SELECT rate::float8 FROM fx_rates
		WHERE currency = $1 AND base_currency = $2 AND as_of_date <= $3::date
		ORDER BY as_of_date DESC LIMIT 1`, currency, base, time.Now().UTC().Format("2006-01-02")).Scan(&rate)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && rate <= 0) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return rate, true, nil
}

// attachPOBaseTotals sets BaseTotal on each PO: the total at the PO's frozen
// FX rate, or at the current rate when it was never stamped. Left nil when no
// rate is on file for its currency.
func attachPOBaseTotals(ctx context.Context, q querier, pos []*models.Po) error {
	if len(pos) == 0 {
		return nil
	}
	ids := make([]string, 0, len(pos))
	for _, po := range pos {
		ids = append(ids, po.ID)
	}
	type fx struct {
		currency string
		rate     float64
		stamped  bool
	}
	rows, err := q.Query(ctx, `
		SELECT id::text, COALESCE(currency, ''), COALESCE(fx_rate_to_base, 1)::float8, fx_rate_stamped_at IS NOT NULL
		FROM purchase_orders WHERE id::text = ANY($1)`, ids)
	if err != nil {
		return err
	}
	byID := map[string]fx{}
	for rows.Next() {
		var id string
		var f fx
		if err := rows.Scan(&id, &f.currency, &f.rate, &f.stamped); err != nil {
			rows.Close()
			return err
		}
		byID[id] = f
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	current := map[string]*float64{}
	for _, po := range pos {
		f, ok := byID[po.ID]
		if !ok {
			continue
		}
		var rate *float64
		if f.stamped && f.rate > 0 {
			r := f.rate
			rate = &r
		} else {
			c := currencyOrBase(f.currency)
			r, seen := current[c]
			if !seen {
				v, known, err := fxRateToBaseQ(ctx, q, c)
				if err != nil {
					return err
				}
				if known {
					r = &v
				}
				current[c] = r
			}
			rate = r
		}
		if rate != nil {
			bt := po.Total * *rate
			po.BaseTotal = &bt
		}
	}
	return nil
}

// attachPOApprovals sets Approval on each PO (the GET .../approval object),
// with one query for the tiers and one for the page's signatures. Expects
// BaseTotal attached first; falls back to Total when no rate is known.
func attachPOApprovals(ctx context.Context, q querier, pos []*models.Po) error {
	if len(pos) == 0 {
		return nil
	}
	tiers, err := (*Procurement)(nil).poApprovalTiers(ctx, q)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(pos))
	for _, po := range pos {
		ids = append(ids, po.ID)
	}
	rows, err := q.Query(ctx, `
		SELECT po_id::text, tier, actor, decided_at, note FROM purchase_order_approvals
		WHERE po_id::text = ANY($1) AND decision = 'approved' AND voided_at IS NULL
		ORDER BY po_id, tier`, ids)
	if err != nil {
		return err
	}
	signed := map[string][]POSignature{}
	for rows.Next() {
		var poID string
		var s POSignature
		var at time.Time
		if err := rows.Scan(&poID, &s.Tier, &s.By, &at, &s.Note); err != nil {
			rows.Close()
			return err
		}
		s.At = at.UTC().Format(time.RFC3339)
		signed[poID] = append(signed[poID], s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, po := range pos {
		base := po.Total
		if po.BaseTotal != nil {
			base = *po.BaseTotal
		}
		po.Approval = buildPOApproval(requiredTiers(tiers, base), signed[po.ID], poApprovedLike(po.Status))
	}
	return nil
}

// enrichPOs attaches base totals and approval positions.
func enrichPOs(ctx context.Context, q querier, pos []models.Po) error {
	ptrs := make([]*models.Po, len(pos))
	for i := range pos {
		ptrs[i] = &pos[i]
	}
	if err := attachPOBaseTotals(ctx, q, ptrs); err != nil {
		return err
	}
	return attachPOApprovals(ctx, q, ptrs)
}
