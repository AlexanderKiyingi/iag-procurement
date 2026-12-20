package repo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Changing a tender's closing date (plan 3.3). It is refused once the quotes
// are open (the date has passed, or the RFQ is under evaluation), and when the
// new date is already past. A change is written to rfq_due_changes and raised
// in the in-app notification feed, naming the suppliers invited, so nobody
// bids to a date that has moved. Nothing is sent outside.
func (p *Procurement) rfqDueChange(ctx context.Context, tx pgx.Tx, st rfqState, next *time.Time, actor string) error {
	sameDay := func(a, b *time.Time) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return a.UTC().Format("2006-01-02") == b.UTC().Format("2006-01-02")
	}
	if sameDay(st.due, next) {
		return nil
	}
	now := time.Now().UTC()
	label := st.title
	var docNo string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(doc_no, '') FROM rfqs WHERE id::text = $1`, st.id).Scan(&docNo); err != nil {
		return err
	}
	if docNo != "" {
		label = docNo
	}
	if st.scoringLocked(now) {
		return refuse(ErrConflict, fmt.Sprintf("RFQ %s has closed for quotes, so its closing date can no longer change.", label))
	}
	if next != nil && next.UTC().Before(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)) {
		return refuse(ErrInvalidArgument, "The closing date cannot be in the past.")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO rfq_due_changes (rfq_id, old_due, new_due, invited_count, changed_by) VALUES ($1::uuid, $2, $3, $4, $5)`,
		st.id, st.due, next, len(st.invited), auditOr(actor)); err != nil {
		return err
	}
	from, to := "no date", "no date"
	if st.due != nil {
		from = st.due.UTC().Format("2 Jan 2006")
	}
	if next != nil {
		to = next.UTC().Format("2 Jan 2006")
	}
	var names []string
	if len(st.invited) > 0 {
		rows, err := tx.Query(ctx, `SELECT name FROM vendors WHERE id::text = ANY($1) ORDER BY name`, st.invited)
		if err != nil {
			return err
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			names = append(names, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	body := fmt.Sprintf("The closing date of %s moved from %s to %s.", label, from, to)
	if len(names) > 0 {
		body += " Invited: " + strings.Join(names, ", ") + "."
	}
	if _, err := tx.Exec(ctx, `INSERT INTO notifications (event_type, title, body, severity) VALUES ('rfq.due_changed', $1, $2, 'info')`,
		fmt.Sprintf("RFQ %s: closing date changed", label), body); err != nil {
		return err
	}
	return p.auditTx(ctx, tx, actor, "rfq.due_changed", st.id, body)
}
