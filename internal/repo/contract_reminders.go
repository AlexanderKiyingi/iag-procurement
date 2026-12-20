package repo

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// RemindContractsEnding raises an in-app notification for each live contract
// that ends within one of the configured numbers of days (60 and 30 by
// default). Nobody outside the company is told.
//
// A contract is told about at the smallest number it has reached, once: the
// (contract, end date, days) row in contract_reminders is inserted before the
// notification, in the same transaction, and its primary key lets only one
// runner (or one of two service copies) win. A contract first seen at 20 days
// gets the 30-day reminder only; one whose end date moves is reminded afresh.
// It returns how many reminders were raised.
func (p *Procurement) RemindContractsEnding(ctx context.Context, now time.Time) (int, error) {
	days := append([]int(nil), p.ctl().ContractRemindDays...)
	if len(days) == 0 {
		return 0, nil
	}
	sort.Ints(days)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	horizon := today.AddDate(0, 0, days[len(days)-1])
	closed := make([]string, 0, len(closedContractStatuses))
	for s := range closedContractStatuses {
		closed = append(closed, s)
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id::text, COALESCE(NULLIF(doc_no, ''), title), title, end_date
		FROM contracts
		WHERE end_date IS NOT NULL AND end_date >= $1::date AND end_date <= $2::date
		  AND lower(status) <> ALL($3)
		ORDER BY end_date, id`, today, horizon, closed)
	if err != nil {
		return 0, err
	}
	type due struct {
		id, name, title string
		end             time.Time
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.id, &d.name, &d.title, &d.end); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	sent := 0
	for _, d := range list {
		left := int(d.end.Sub(today).Hours() / 24)
		n := 0
		for _, k := range days {
			if left <= k {
				n = k
				break
			}
		}
		if n == 0 {
			continue
		}
		tx, err := p.pool.Begin(ctx)
		if err != nil {
			return sent, err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO contract_reminders (contract_id, end_date, days_before) VALUES ($1::uuid, $2::date, $3)
			ON CONFLICT DO NOTHING`, d.id, d.end, n)
		if err != nil {
			tx.Rollback(ctx)
			return sent, err
		}
		if tag.RowsAffected() == 1 {
			title := fmt.Sprintf("Contract %s ends %s", d.name, d.end.Format("2 Jan 2006"))
			body := fmt.Sprintf("%s ends in %d day(s). Renew it, or arrange another supplier, before then.", d.title, left)
			if left == 0 {
				body = d.title + " ends today."
			}
			if _, err := tx.Exec(ctx, `INSERT INTO notifications (event_type, title, body, severity) VALUES ('contract.ending', $1, $2, 'warning')`, title, body); err != nil {
				tx.Rollback(ctx)
				return sent, err
			}
			sent++
		}
		if err := tx.Commit(ctx); err != nil {
			return sent, err
		}
	}
	return sent, nil
}
