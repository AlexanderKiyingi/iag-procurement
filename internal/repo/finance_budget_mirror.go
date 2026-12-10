package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/models"
)

// FinancePlanLine is one approved finance plan line from finance.budget.upserted.
type FinancePlanLine struct {
	Code     string  // stable FIN:{entity}:{period}:{account}:{cc} key
	Period   string  // YYYY-MM
	Amount   float64 // approved plan amount, base currency
	Dept     string  // canonical cost-centre code
	Account  string  // finance account code
	EntityID string  // finance entity uuid
	Version  int64   // finance budgets.version; 0 = sender predates versioning
}

// ErrStaleFinanceBudget means the event's version is not newer than the one
// already applied to the envelope (replay or out-of-order delivery).
var ErrStaleFinanceBudget = errors.New("finance budget event is not newer than the mirrored version")

// UpsertBudgetFromFinance mirrors an approved finance plan line into a
// procurement envelope. allocated = plan amount + carried_in, so a period-close
// carry-forward survives a later plan update and vice versa. Encumbrance
// balances are untouched. A versioned event no newer than the stored version
// returns ErrStaleFinanceBudget and changes nothing. Emits a commitment snapshot
// so finance's read model sees the new allocation.
func (p *Procurement) UpsertBudgetFromFinance(ctx context.Context, line FinancePlanLine) (*models.Budget, error) {
	code := strings.TrimSpace(line.Code)
	period := strings.TrimSpace(line.Period)
	dept := strings.TrimSpace(line.Dept)
	if code == "" || period == "" {
		return nil, fmt.Errorf("%w: code and period are required", ErrInvalidArgument)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var (
		id                               string
		pre, committed, spent, carriedIn float64
		storedVersion                    int64
	)
	err = tx.QueryRow(ctx, `
		SELECT id::text, pre_committed, committed, spent, carried_in, finance_version
		FROM budgets WHERE code = $1
		FOR UPDATE`, code).Scan(&id, &pre, &committed, &spent, &carriedIn, &storedVersion)
	periodEnd := periodEndArg(period)
	action := "update"
	switch {
	case err == nil:
		if line.Version > 0 && line.Version <= storedVersion {
			return nil, fmt.Errorf("%w: event v%d, envelope at v%d", ErrStaleFinanceBudget, line.Version, storedVersion)
		}
		version := storedVersion
		if line.Version > 0 {
			version = line.Version
		}
		if _, err := tx.Exec(ctx, `
			UPDATE budgets SET
				period = $2,
				finance_allocated = $3,
				allocated = $3 + carried_in,
				remaining = $3 + carried_in - pre_committed - committed - spent,
				dept = $4,
				account_code = $5,
				entity_id = $6,
				finance_version = $7,
				period_end = COALESCE(period_end, $8::date)
			WHERE id = $1::uuid`,
			id, period, line.Amount, dept, line.Account, line.EntityID, version, periodEnd); err != nil {
			return nil, err
		}
	case errors.Is(err, pgx.ErrNoRows):
		action = "create"
		// FIN envelopes are always in platform base currency (empty = base).
		if err := tx.QueryRow(ctx, `
			INSERT INTO budgets (code, period, allocated, finance_allocated, committed, spent, remaining,
				dept, account_code, entity_id, finance_version, period_end, currency)
			VALUES ($1,$2,$3,$3,0,0,$3,$4,$5,$6,$7,$8::date,'') RETURNING id::text`,
			code, period, line.Amount, dept, line.Account, line.EntityID, line.Version, periodEnd,
		).Scan(&id); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`,
		"system:iag.finance", action, id,
		fmt.Sprintf("finance mirror plan=%.2f carried_in=%.2f dept=%s account=%s period=%s v%d",
			line.Amount, carriedIn, dept, line.Account, period, line.Version),
	); err != nil {
		return nil, err
	}
	if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := p.flagOvercommitment(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	allocated := line.Amount + carriedIn
	return &models.Budget{
		ID: id, Code: code, Period: period, Allocated: allocated,
		PreCommitted: pre, Committed: committed, Spent: spent,
		Remaining: allocated - pre - committed - spent, Dept: dept,
	}, nil
}

// flagOvercommitment raises a budget.overcommitted alert when an envelope's
// allocation is below what is already reserved against it (pre-committed +
// committed + spent) — finance cut a plan line under live commitments. Nothing
// is released; the alert (in-app notification plus
// procurement.budget.overcommitted on the outbox) tells budget owners to act.
func (p *Procurement) flagOvercommitment(ctx context.Context, tx pgx.Tx, budgetID string) error {
	var s events.BudgetCommitmentSnapshot
	s.BudgetID = budgetID
	err := tx.QueryRow(ctx, `
		SELECT code, period, COALESCE(dept, ''), account_code, entity_id, allocated, pre_committed, committed, spent
		FROM budgets WHERE id = $1`, budgetID,
	).Scan(&s.Code, &s.Period, &s.Dept, &s.AccountCode, &s.EntityID, &s.Allocated, &s.PreCommitted, &s.Committed, &s.Spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	reserved := s.PreCommitted + s.Committed + s.Spent
	shortfall := reserved - s.Allocated
	if shortfall <= 0.005 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO notifications (event_type, title, body, severity)
		VALUES ($1, $2, $3, 'critical')`,
		events.TypeBudgetOvercommitted,
		fmt.Sprintf("Budget over-committed: %s", s.Code),
		fmt.Sprintf("Envelope %s (%s, dept %s) is now allocated %.2f but %.2f is already reserved (pre-committed %.2f, committed %.2f, spent %.2f): short by %.2f.",
			s.Code, s.Period, s.Dept, s.Allocated, reserved, s.PreCommitted, s.Committed, s.Spent, shortfall),
	); err != nil {
		return err
	}
	if p.outbox == nil {
		return nil
	}
	key, payload, err := events.BuildBudgetOvercommitted(s, shortfall)
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeBudgetOvercommitted, key, payload)
}
