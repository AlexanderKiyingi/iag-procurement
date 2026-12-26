package repo

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// DraftReservation is one Draft purchase order that still holds budget from the
// time orders reserved when they were created.
type DraftReservation struct {
	POID          string  `json:"poId"`
	DocNo         string  `json:"docNo"`
	BudgetID      string  `json:"budgetId"`
	RequisitionID string  `json:"requisitionId,omitempty"`
	Total         float64 `json:"total"`
	Currency      string  `json:"currency"`
	// OpenBase is the part of the commitment (base currency) that would be
	// given back: the total less any recognised spend.
	OpenBase float64 `json:"openBase"`
}

// ReleaseDraftReservations finds purchase orders that are in Draft yet still
// hold a commitment (budget_committed), and, when apply is true, releases each:
// the unreceived part of the commitment goes back to the envelope and the
// requisition's pre-commit is restored if that order had converted it. A Draft
// reserves nothing under the current rules; this clears what the old rule
// left behind. Each order is handled in its own transaction and is idempotent
// on budget_committed, so a repeat run (or a concurrent submit) is harmless.
// With apply false nothing is changed.
func (p *Procurement) ReleaseDraftReservations(ctx context.Context, apply bool, actor string) ([]DraftReservation, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id::text FROM purchase_orders
		WHERE lower(status) = 'draft' AND budget_committed
		ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := []DraftReservation{}
	if actor = strings.TrimSpace(actor); actor == "" {
		actor = "system"
	}
	for _, id := range ids {
		r, err := p.releaseOneDraftReservation(ctx, id, apply, actor)
		if err != nil {
			return out, fmt.Errorf("purchase order %s: %w", id, err)
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (p *Procurement) releaseOneDraftReservation(ctx context.Context, id string, apply bool, actor string) (*DraftReservation, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var r DraftReservation
	var total, spent decimal.Decimal
	err = tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(doc_no,''), COALESCE(budget_id::text,''), COALESCE(requisition_id::text,''),
		       total, COALESCE(currency,''), spent_recognized
		FROM purchase_orders
		WHERE id = $1 AND lower(status) = 'draft' AND budget_committed FOR UPDATE`, id,
	).Scan(&r.POID, &r.DocNo, &r.BudgetID, &r.RequisitionID, &total, &r.Currency, &spent)
	if err == pgx.ErrNoRows {
		return nil, nil // submitted or released since the list was read
	}
	if err != nil {
		return nil, err
	}
	r.Total = moneyFloat(total)
	baseTotal, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", id, total, false)
	if err != nil {
		return nil, err
	}
	baseSpent, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", id, spent, false)
	if err != nil {
		return nil, err
	}
	r.OpenBase = moneyFloat(baseTotal.Sub(baseSpent))
	if !apply {
		return &r, nil
	}
	if err := p.releasePOReservation(ctx, tx, id, r.BudgetID, r.RequisitionID, total, spent); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "update", id, "draft purchase order released its budget reservation"); err != nil {
		return nil, err
	}
	return &r, tx.Commit(ctx)
}
