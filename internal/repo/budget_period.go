package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// BudgetCloseFilter narrows which budgets a period-close affects. Zero value
// (all fields empty/false) closes every still-open budget.
type BudgetCloseFilter struct {
	Period   string // optional exact period label match (e.g. "FY2026")
	BudgetID string // optional single budget id
	DueOnly  bool   // only budgets whose period_end has passed (scheduler use)
}

// CloseBudgetPeriod closes the matching open budgets under a policy and returns
// the ids closed. Idempotent: budgets already closed (period_closed_at set) are
// skipped. Runs in one transaction.
//
//   - "lapse": release open encumbrances — pre_committed and committed go to 0,
//     remaining = allocated - spent. Open commitments do NOT carry into the next
//     period. No next-period envelope is created.
//   - "carry": stamp period_closed_at; keep encumbrance balances on the closed
//     row (later receipts still recognize spend there); ADD the unspent,
//     unreserved headroom (allocated - pre - committed - spent, floored at 0)
//     to the next period's envelope as carried_in, creating it when missing
//     and rewriting FIN:… period segments. carried_in is kept apart from the
//     finance plan amount, so a later finance.budget.upserted sets
//     allocated = plan + carried_in instead of overwriting the carry.
//
// Every closed and every receiving envelope emits a commitment snapshot so
// finance's read model reflects the close.
func (p *Procurement) CloseBudgetPeriod(ctx context.Context, policy string, f BudgetCloseFilter, auditUser string) ([]string, error) {
	policy = strings.ToLower(strings.TrimSpace(policy))
	if policy != "lapse" && policy != "carry" {
		return nil, fmt.Errorf("%w: policy must be 'lapse' or 'carry'", ErrInvalidArgument)
	}

	where := []string{"period_closed_at IS NULL"}
	args := []any{}
	if s := strings.TrimSpace(f.Period); s != "" {
		args = append(args, s)
		where = append(where, fmt.Sprintf("period = $%d", len(args)))
	}
	if s := strings.TrimSpace(f.BudgetID); s != "" {
		args = append(args, s)
		where = append(where, fmt.Sprintf("id = $%d", len(args)))
	}
	if f.DueOnly {
		where = append(where, "period_end IS NOT NULL AND period_end < CURRENT_DATE")
	}
	whereSQL := strings.Join(where, " AND ")

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if auditUser == "" {
		auditUser = "system"
	}

	var ids []string
	switch policy {
	case "lapse":
		rows, err := tx.Query(ctx,
			`UPDATE budgets SET pre_committed = 0, committed = 0, remaining = allocated - spent, period_closed_at = NOW()
			 WHERE `+whereSQL+` RETURNING id::text`, args...)
		if err != nil {
			return nil, err
		}
		ids, err = scanIDs(rows)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, id); err != nil {
				return nil, err
			}
		}
	case "carry":
		rows, err := tx.Query(ctx, `
			SELECT id::text, code, period, allocated, pre_committed, committed, spent, remaining, dept
			FROM budgets WHERE `+whereSQL+` FOR UPDATE`, args...)
		if err != nil {
			return nil, err
		}
		type carryRow struct {
			id, code, period, dept                   string
			allocated, pre, committed, spent, remain decimal.Decimal
		}
		var list []carryRow
		for rows.Next() {
			var r carryRow
			if err := rows.Scan(&r.id, &r.code, &r.period, &r.allocated, &r.pre, &r.committed, &r.spent, &r.remain, &r.dept); err != nil {
				rows.Close()
				return nil, err
			}
			list = append(list, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		for _, r := range list {
			if _, err := tx.Exec(ctx, `UPDATE budgets SET period_closed_at = NOW() WHERE id = $1::uuid`, r.id); err != nil {
				return nil, err
			}
			ids = append(ids, r.id)
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, r.id); err != nil {
				return nil, err
			}

			nextPeriod, ok := NextPeriodLabel(r.period)
			if !ok {
				continue
			}
			nextCode := RewriteFINPeriodCode(r.code, r.period, nextPeriod)
			if nextCode == r.code && strings.HasPrefix(r.code, "FIN:") {
				// Could not rewrite; still try a distinct code suffix to avoid unique collision.
				nextCode = r.code + ":" + nextPeriod
			} else if !strings.HasPrefix(r.code, "FIN:") {
				// Legacy envelopes: keep code uniqueness by appending next period when needed.
				var exists bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM budgets WHERE code = $1)`, nextCode).Scan(&exists); err != nil {
					return nil, err
				}
				if exists || nextCode == r.code {
					nextCode = r.code + "-" + nextPeriod
				}
			}

			// Headroom left after keeping the encumbrance on the closed row.
			carry := r.allocated.Sub(r.pre).Sub(r.committed).Sub(r.spent)
			if !carry.IsPositive() {
				continue
			}
			periodEnd := periodEndArg(nextPeriod)

			var existingID string
			var existingClosed bool
			err := tx.QueryRow(ctx, `
				SELECT id::text, period_closed_at IS NOT NULL FROM budgets
				WHERE code = $1
				ORDER BY (period_closed_at IS NULL) DESC
				LIMIT 1`, nextCode).Scan(&existingID, &existingClosed)
			var newID string
			switch {
			case err == nil && existingClosed:
				// The next period is already closed too; nowhere to carry into.
				if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
					auditUser, "budget.period.carry_skipped", r.id,
					fmt.Sprintf("next envelope %s (%s) is closed; %s not carried", existingID, nextCode, fmt2(carry)),
				); err != nil {
					return nil, err
				}
				continue
			case err == nil:
				if _, err := tx.Exec(ctx, `
					UPDATE budgets SET
						carried_in = carried_in + $2,
						allocated = allocated + $2,
						remaining = remaining + $2,
						dept = COALESCE(NULLIF(dept,''), $3),
						period_end = COALESCE(period_end, $4::date)
					WHERE id = $1::uuid`,
					existingID, carry, r.dept, periodEnd,
				); err != nil {
					return nil, err
				}
				newID = existingID
			case errors.Is(err, pgx.ErrNoRows):
				if err := tx.QueryRow(ctx, `
					INSERT INTO budgets (code, period, allocated, carried_in, pre_committed, committed, spent, remaining,
						dept, account_code, entity_id, period_end, currency)
					SELECT $1, $2, $3, $3, 0, 0, 0, $3, $4, account_code, entity_id, $5::date, currency
					FROM budgets WHERE id = $6::uuid
					RETURNING id::text`,
					nextCode, nextPeriod, carry, r.dept, periodEnd, r.id,
				).Scan(&newID); err != nil {
					return nil, err
				}
			default:
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
				auditUser, "budget.period.carry", newID,
				fmt.Sprintf("from=%s period=%s→%s carried_in+=%s", r.id, r.period, nextPeriod, fmt2(carry)),
			); err != nil {
				return nil, err
			}
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, newID); err != nil {
				return nil, err
			}
		}
	}

	for _, id := range ids {
		if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
			auditUser, "budget.period.close", id, "policy="+policy,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return ids, nil
}

func scanIDs(rows pgx.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// periodEndArg returns a DATE-compatible string or nil when unknown.
func periodEndArg(period string) any {
	if pe, ok := DerivePeriodEnd(period); ok {
		return pe.Format("2006-01-02")
	}
	return nil
}
