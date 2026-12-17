package notifications

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"iag-procurement/backend/internal/notifyclient"
)

// Budget alert emails.
//
// The ledger transaction that raises a budget alert (a threshold crossing, or
// finance cutting a plan line below live commitments) writes the in-app
// notification and a pending row in budget_alert_emails together. This file
// sends those rows after commit: a ticker in cmd/server claims due rows,
// resolves recipients from configuration, and dispatches through the central
// iag-notifications service. Nothing here writes another in-app row.

// BudgetAlertRecipients returns the addresses for a department's budget
// alerts: BUDGET_ALERT_EMAILS (comma-separated, every department) plus
// BUDGET_ALERT_EMAILS_<DEPT>, where DEPT is the canonical cost-centre code
// upper-cased with any character other than A-Z and 0-9 replaced by '_'
// (BUDGET_ALERT_EMAILS_PROD, BUDGET_ALERT_EMAILS_MAINT). Addresses are
// trimmed and de-duplicated case-insensitively; order is preserved.
func BudgetAlertRecipients(dept string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' }) {
			addr := strings.TrimSpace(part)
			if addr == "" || !strings.Contains(addr, "@") {
				continue
			}
			key := strings.ToLower(addr)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, addr)
		}
	}
	add(os.Getenv("BUDGET_ALERT_EMAILS"))
	if key := BudgetAlertDeptEnvKey(dept); key != "" {
		add(os.Getenv(key))
	}
	return out
}

// BudgetAlertDeptEnvKey is the per-department variable name for dept, or ""
// when dept is blank.
func BudgetAlertDeptEnvKey(dept string) string {
	dept = strings.TrimSpace(dept)
	if dept == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(dept) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "BUDGET_ALERT_EMAILS_" + b.String()
}

// pendingBudgetAlertEmail is one claimed budget_alert_emails row.
type pendingBudgetAlertEmail struct {
	ID        int64
	EventType string
	Dept      string
	Title     string
	Body      string
	Attempts  int
}

// budgetAlertEmailLease is how long a claimed row is hidden from other
// dispatchers. A process that dies mid-send leaves the row pending; it is
// picked up again once the lease lapses, and the stable event id stops the
// central service from delivering it twice.
const budgetAlertEmailLease = 5 * time.Minute

// budgetAlertEmailMaxAttempts is when a row that keeps failing to dispatch is
// marked failed instead of retried.
const budgetAlertEmailMaxAttempts = 8

// claimBudgetAlertEmails leases up to limit due pending rows.
func (s *Store) claimBudgetAlertEmails(ctx context.Context, limit int) ([]pendingBudgetAlertEmail, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE budget_alert_emails e
		SET attempts = e.attempts + 1,
		    next_attempt_at = NOW() + make_interval(secs => $2)
		WHERE e.id IN (
			SELECT id FROM budget_alert_emails
			WHERE status = 'pending' AND next_attempt_at <= NOW()
			ORDER BY next_attempt_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED)
		RETURNING e.id, e.event_type, e.dept, e.title, e.body, e.attempts`,
		limit, budgetAlertEmailLease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingBudgetAlertEmail
	for rows.Next() {
		var r pendingBudgetAlertEmail
		if err := rows.Scan(&r.ID, &r.EventType, &r.Dept, &r.Title, &r.Body, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// finishBudgetAlertEmail records a terminal status (sent, skipped, failed).
func (s *Store) finishBudgetAlertEmail(ctx context.Context, id int64, status string, recipients []string, lastErr string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE budget_alert_emails
		SET status = $2, recipients = $3, last_error = $4,
		    sent_at = CASE WHEN $2 = 'sent' THEN NOW() ELSE sent_at END
		WHERE id = $1`,
		id, status, strings.Join(recipients, ","), lastErr)
	return err
}

// retryBudgetAlertEmail leaves a row pending and schedules the next attempt.
func (s *Store) retryBudgetAlertEmail(ctx context.Context, id int64, after time.Duration, recipients []string, lastErr string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE budget_alert_emails
		SET next_attempt_at = NOW() + make_interval(secs => $2), recipients = $3, last_error = $4
		WHERE id = $1 AND status = 'pending'`,
		id, after.Seconds(), strings.Join(recipients, ","), lastErr)
	return err
}

// budgetAlertRetryDelay backs off exponentially from one minute, capped at an
// hour.
func budgetAlertRetryDelay(attempts int) time.Duration {
	d := time.Minute
	for i := 1; i < attempts && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// DispatchBudgetAlertEmails sends up to limit pending budget alert emails and
// reports how many reached a terminal state as sent. Each row is one alert:
// every recipient gets a dispatch keyed on "procurement.budget_alert.<id>", so
// a retry after a partial failure re-sends only to addresses the central
// service has not already accepted. A row with no configured recipients is
// marked skipped (the in-app notification still stands). Errors on one row do
// not stop the others.
func (s *Service) DispatchBudgetAlertEmails(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	claimed, err := s.store.claimBudgetAlertEmails(ctx, limit)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range claimed {
		recipients := BudgetAlertRecipients(r.Dept)
		if len(recipients) == 0 {
			note := "no recipients configured: set BUDGET_ALERT_EMAILS"
			if key := BudgetAlertDeptEnvKey(r.Dept); key != "" {
				note += " or " + key
			}
			if err := s.store.finishBudgetAlertEmail(ctx, r.ID, "skipped", nil, note); err != nil {
				return sent, err
			}
			continue
		}
		eventID := "procurement.budget_alert." + strconv.FormatInt(r.ID, 10)
		var failures []string
		for _, to := range recipients {
			_, err := s.notify.Dispatch(ctx, notifyclient.DispatchRequest{
				Channel:    "email",
				Recipient:  to,
				TemplateID: "procurement.alert",
				Variables:  map[string]string{"Title": r.Title, "Body": r.Body},
				EventID:    eventID,
			})
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", to, err))
			}
		}
		if len(failures) == 0 {
			if err := s.store.finishBudgetAlertEmail(ctx, r.ID, "sent", recipients, ""); err != nil {
				return sent, err
			}
			sent++
			continue
		}
		lastErr := strings.Join(failures, "; ")
		slog.WarnContext(ctx, "budget alert email dispatch failed",
			"id", r.ID, "eventType", r.EventType, "attempt", r.Attempts, "err", lastErr)
		if r.Attempts >= budgetAlertEmailMaxAttempts {
			if err := s.store.finishBudgetAlertEmail(ctx, r.ID, "failed", recipients, lastErr); err != nil {
				return sent, err
			}
			continue
		}
		if err := s.store.retryBudgetAlertEmail(ctx, r.ID, budgetAlertRetryDelay(r.Attempts), recipients, lastErr); err != nil {
			return sent, err
		}
	}
	return sent, nil
}
