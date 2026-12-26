package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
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

// maybeEmitBudgetThresholdAlerts writes idempotent alerts when
// consumed/allocated crosses configured thresholds: an in-app notification plus
// a pending email (budget_alert_emails) that the background dispatcher sends
// after commit. Soft-only; what happens past 100% is the control level's call. Called inside the same
// transaction as commitment updates. The crossing test is exact decimal
// arithmetic (consumed*100 >= threshold*allocated), with no float tolerance.
func (p *Procurement) maybeEmitBudgetThresholdAlerts(ctx context.Context, tx pgx.Tx, budgetID string) error {
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" {
		return nil
	}
	var code, period, dept string
	var allocated, pre, committed, spent decimal.Decimal
	err := tx.QueryRow(ctx, `
		SELECT code, period, COALESCE(dept, ''), allocated, pre_committed, committed, spent
		FROM budgets WHERE id = $1`, budgetID,
	).Scan(&code, &period, &dept, &allocated, &pre, &committed, &spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !allocated.IsPositive() {
		return nil
	}
	hundred := decimal.NewFromInt(100)
	consumed := pre.Add(committed).Add(spent)
	consumedPct := consumed.Mul(hundred).DivRound(allocated, 4)
	for _, thrF := range BudgetAlertThresholds() {
		thr := money(thrF)
		if consumed.Mul(hundred).LessThan(thr.Mul(allocated)) {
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
		title := fmt.Sprintf("Budget %s%% consumed: %s", thr.Round(0).String(), code)
		body := fmt.Sprintf(
			"Envelope %s (%s, dept %s) is at %s%% of allocated (%s of %s). Threshold %s%%. This is advisory; past 100%% the department's control level applies (hard stop, warn or off).",
			code, period, dept, consumedPct.StringFixed(1), fmt2(consumed), fmt2(allocated), thr.Round(0).String(),
		)
		severity := "warning"
		if thr.GreaterThanOrEqual(decimal.NewFromInt(90)) {
			severity = "critical"
		}
		if err := p.insertBudgetAlert(ctx, tx, "budget.threshold", budgetID, dept, title, body, severity); err != nil {
			return err
		}
	}
	return nil
}

// insertBudgetAlert writes the in-app notification for a budget alert and,
// in the same transaction, the pending email the dispatcher sends after
// commit. The email row points at the in-app row so the two are one alert:
// the dispatcher never writes a second notification.
func (p *Procurement) insertBudgetAlert(ctx context.Context, tx pgx.Tx, eventType, budgetID, dept, title, body, severity string) error {
	var notificationID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO notifications (event_type, title, body, severity)
		VALUES ($1, $2, $3, $4) RETURNING id`,
		eventType, title, body, severity,
	).Scan(&notificationID); err != nil {
		return err
	}
	var budgetArg any
	if strings.TrimSpace(budgetID) != "" {
		budgetArg = budgetID
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO budget_alert_emails (notification_id, event_type, budget_id, dept, title, body)
		VALUES ($1, $2, $3::uuid, $4, $5, $6)`,
		notificationID, eventType, budgetArg, CanonicalDeptCode(dept), title, body,
	)
	return err
}
