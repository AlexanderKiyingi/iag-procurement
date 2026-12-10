package repo

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// BudgetAlertThresholds returns burn % levels that trigger soft alerts.
// Config: BUDGET_ALERT_THRESHOLDS=80,90 (comma-separated). Defaults 80,90.
func BudgetAlertThresholds() []float64 {
	raw := strings.TrimSpace(os.Getenv("BUDGET_ALERT_THRESHOLDS"))
	if raw == "" {
		return []float64{80, 90}
	}
	var out []float64
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, err := strconv.ParseFloat(part, 64)
		if err != nil || v <= 0 || v > 100 {
			continue
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return []float64{80, 90}
	}
	return out
}

// maybeEmitBudgetThresholdAlerts writes idempotent in-app notifications when
// consumed/allocated crosses configured thresholds. Soft-only; hard refuse is
// unchanged. Called inside the same transaction as commitment updates.
func (p *Procurement) maybeEmitBudgetThresholdAlerts(ctx context.Context, tx pgx.Tx, budgetID string) error {
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" {
		return nil
	}
	var code, period, dept string
	var allocated, pre, committed, spent float64
	err := tx.QueryRow(ctx, `
		SELECT code, period, COALESCE(dept, ''), allocated, pre_committed, committed, spent
		FROM budgets WHERE id = $1`, budgetID,
	).Scan(&code, &period, &dept, &allocated, &pre, &committed, &spent)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if allocated <= 0 {
		return nil
	}
	consumedPct := (pre + committed + spent) / allocated * 100
	for _, thr := range BudgetAlertThresholds() {
		if consumedPct+1e-9 < thr {
			continue
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO budget_alert_sent (budget_id, threshold_pct, period)
			VALUES ($1::uuid, $2, $3)
			ON CONFLICT DO NOTHING`,
			budgetID, thr, period,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		title := fmt.Sprintf("Budget %.0f%% consumed: %s", thr, code)
		body := fmt.Sprintf(
			"Envelope %s (%s, dept %s) is at %.1f%% of allocated (%.2f of %.2f). Threshold %.0f%%. This is advisory — hard overspend blocks still apply at 100%%.",
			code, period, dept, consumedPct, pre+committed+spent, allocated, thr,
		)
		severity := "warning"
		if thr >= 90 {
			severity = "critical"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO notifications (event_type, title, body, severity)
			VALUES ($1, $2, $3, $4)`,
			"budget.threshold", title, body, severity,
		); err != nil {
			return err
		}
	}
	return nil
}
