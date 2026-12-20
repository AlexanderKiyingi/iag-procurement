package notifications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/notifyclient"
)

// Supplier emails (plan 4.3). The rows are written inside the transaction that
// causes them (internal/repo/supplier_messages.go) and only while their type is
// switched on; this sends them after commit, the way budget alert emails go.
//
// Three rules live here, not in the callers:
//   - the supplier's address is read now, not when the row was written;
//   - when the setting message_test_address is set, every message goes there
//     instead, saying whom it was meant for, so a rehearsal reaches no supplier;
//   - a tender decision is not sent until the tender is awarded, so nothing
//     leaves a sealed tender before it is opened.

const supplierMessageLease = 5 * time.Minute
const supplierMessageMaxAttempts = 8

type pendingSupplierMessage struct {
	ID       int64
	Type     string
	VendorID string
	Title    string
	Body     string
	Attempts int
}

func (s *Store) claimSupplierMessages(ctx context.Context, limit int) ([]pendingSupplierMessage, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE supplier_messages m
		SET attempts = m.attempts + 1, next_attempt_at = NOW() + make_interval(secs => $2)
		WHERE m.id IN (
			SELECT id FROM supplier_messages q
			WHERE q.status = 'pending' AND q.next_attempt_at <= NOW()
			  AND (q.message_type <> 'tender_decided' OR EXISTS (
			        SELECT 1 FROM rfqs r WHERE r.id::text = q.subject_id AND lower(r.status) IN ('awarded', 'closed')))
			ORDER BY q.next_attempt_at, q.id
			LIMIT $1
			FOR UPDATE SKIP LOCKED)
		RETURNING m.id, m.message_type, m.vendor_id::text, m.title, m.body, m.attempts`,
		limit, supplierMessageLease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingSupplierMessage
	for rows.Next() {
		var r pendingSupplierMessage
		if err := rows.Scan(&r.ID, &r.Type, &r.VendorID, &r.Title, &r.Body, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) finishSupplierMessage(ctx context.Context, id int64, status string, recipients []string, lastErr string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE supplier_messages SET status = $2, recipients = $3, last_error = $4,
		       sent_at = CASE WHEN $2 = 'sent' THEN NOW() ELSE sent_at END
		WHERE id = $1`, id, status, strings.Join(recipients, ","), lastErr)
	return err
}

func (s *Store) retrySupplierMessage(ctx context.Context, id int64, after time.Duration, recipients []string, lastErr string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE supplier_messages SET next_attempt_at = NOW() + make_interval(secs => $2), recipients = $3, last_error = $4
		WHERE id = $1 AND status = 'pending'`, id, after.Seconds(), strings.Join(recipients, ","), lastErr)
	return err
}

// supplierSettingValue reads supplier_settings, "" when unset.
func (s *Store) supplierSettingValue(ctx context.Context, key string) (string, error) {
	var v string
	err := s.pool.QueryRow(ctx, `SELECT value FROM supplier_settings WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func splitAddresses(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' }) {
		a := strings.TrimSpace(part)
		if a == "" || !strings.Contains(a, "@") || seen[strings.ToLower(a)] {
			continue
		}
		seen[strings.ToLower(a)] = true
		out = append(out, a)
	}
	return out
}

// DispatchSupplierMessages sends up to limit due supplier emails and reports how
// many were sent. A message whose type has since been switched off, or whose
// supplier has no email address, ends "skipped". Failures back off like budget
// alerts and end "failed" after 8 tries. Each message's event id is stable, so
// the central service does not deliver one twice.
func (s *Service) DispatchSupplierMessages(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	claimed, err := s.store.claimSupplierMessages(ctx, limit)
	if err != nil {
		return 0, err
	}
	test, err := s.store.supplierSettingValue(ctx, "message_test_address")
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, m := range claimed {
		on, err := s.store.supplierSettingValue(ctx, "message."+m.Type)
		if err != nil {
			return sent, err
		}
		if on != "on" {
			if err := s.store.finishSupplierMessage(ctx, m.ID, "skipped", nil, "this kind of supplier email was switched off"); err != nil {
				return sent, err
			}
			continue
		}
		var email string
		if err := s.store.pool.QueryRow(ctx, `SELECT email FROM vendors WHERE id::text = $1`, m.VendorID).Scan(&email); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return sent, err
		}
		recipients, body := splitAddresses(email), m.Body
		if test = strings.TrimSpace(test); test != "" {
			body = fmt.Sprintf("[Test copy. This would have gone to: %s]\n\n%s", strings.Join(recipients, ", "), m.Body)
			recipients = []string{test}
		}
		if len(recipients) == 0 {
			if err := s.store.finishSupplierMessage(ctx, m.ID, "skipped", nil, "the supplier has no email address on file"); err != nil {
				return sent, err
			}
			continue
		}
		eventID := "procurement.supplier_message." + strconv.FormatInt(m.ID, 10)
		var failures []string
		unconnected := false
		for _, to := range recipients {
			res, err := s.notify.Dispatch(ctx, notifyclient.DispatchRequest{
				Channel: "email", Recipient: to, TemplateID: "procurement.alert",
				Variables: map[string]string{"Title": m.Title, "Body": body}, EventID: eventID,
			})
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", to, err))
			} else if res != nil && res.Status == notifyclient.StatusNoop {
				unconnected = true
			}
		}
		// Without a notifications service nothing left the building: the log a
		// buyer reads must not say the supplier was told.
		if unconnected {
			if err := s.store.finishSupplierMessage(ctx, m.ID, "skipped", nil, "email is not connected, so nothing was sent"); err != nil {
				return sent, err
			}
			continue
		}
		if len(failures) == 0 {
			if err := s.store.finishSupplierMessage(ctx, m.ID, "sent", recipients, ""); err != nil {
				return sent, err
			}
			sent++
			continue
		}
		lastErr := strings.Join(failures, "; ")
		slog.WarnContext(ctx, "supplier email dispatch failed", "id", m.ID, "type", m.Type, "attempt", m.Attempts, "err", lastErr)
		if m.Attempts >= supplierMessageMaxAttempts {
			if err := s.store.finishSupplierMessage(ctx, m.ID, "failed", recipients, lastErr); err != nil {
				return sent, err
			}
			continue
		}
		if err := s.store.retrySupplierMessage(ctx, m.ID, budgetAlertRetryDelay(m.Attempts), recipients, lastErr); err != nil {
			return sent, err
		}
	}
	return sent, nil
}
