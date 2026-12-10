package repo

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/events"
)

// enqueueBudgetCommitmentSnapshot publishes the envelope's current balances so
// finance can refresh its commitment read model. Soft-check / hard ceiling stay
// local to procurement; this event is visibility only. Also emits idempotent
// soft threshold alerts into the in-app notifications feed.
func (p *Procurement) enqueueBudgetCommitmentSnapshot(ctx context.Context, tx pgx.Tx, budgetID string) error {
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" {
		return nil
	}
	if p.outbox != nil {
		snap := events.BudgetCommitmentSnapshot{BudgetID: budgetID}
		err := tx.QueryRow(ctx, `
			SELECT code, period, COALESCE(dept, ''), account_code, entity_id,
				allocated, pre_committed, committed, spent, remaining, carried_in,
				period_closed_at IS NOT NULL
			FROM budgets WHERE id = $1`, budgetID,
		).Scan(&snap.Code, &snap.Period, &snap.Dept, &snap.AccountCode, &snap.EntityID,
			&snap.Allocated, &snap.PreCommitted, &snap.Committed, &snap.Spent, &snap.Remaining, &snap.CarriedIn,
			&snap.Closed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		key, payload, err := events.BuildBudgetCommitmentChanged(snap)
		if err != nil {
			return err
		}
		if err := p.outbox.EnqueueTx(ctx, tx, events.TypeBudgetCommitmentChanged, key, payload); err != nil {
			return err
		}
	}
	return p.maybeEmitBudgetThresholdAlerts(ctx, tx, budgetID)
}
