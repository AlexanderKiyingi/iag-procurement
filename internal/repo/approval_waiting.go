package repo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What is waiting for an approval, how long, and the reminders about it
// (plan 4.4). Nothing here approves anything.

// WaitingApproval is one document waiting on one approval step.
type WaitingApproval struct {
	Kind               string  `json:"kind"` // requisition | purchase_order | invoice
	ID                 string  `json:"id"`
	Ref                string  `json:"ref"`
	Title              string  `json:"title"`
	Amount             float64 `json:"amount"`
	Currency           string  `json:"currency"`
	Step               string  `json:"step"`
	RequiredPerm       string  `json:"requiredPerm"`
	WaitingSince       string  `json:"waitingSince"`
	WaitingWorkingDays int     `json:"waitingWorkingDays"`
	NextLevel          string  `json:"nextLevel,omitempty"`
	NextLevelPerm      string  `json:"nextLevelPerm,omitempty"`
	stepKey            string
	since              time.Time
}

// workingDaysBetween counts the weekdays after from up to and including to.
// Public holidays are not known to this service and count as working days.
func workingDaysBetween(from, to time.Time) int {
	from = time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	to = time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	n := 0
	for d := from.AddDate(0, 0, 1); !d.After(to); d = d.AddDate(0, 0, 1) {
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n++
		}
	}
	return n
}

func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func (w *WaitingApproval) finish(now time.Time) {
	w.since = dayOf(w.since)
	w.WaitingSince = w.since.Format("2006-01-02")
	w.WaitingWorkingDays = workingDaysBetween(w.since, now)
}

// nextTierAfter is the first required tier above the one now waiting.
func nextTierAfter(required []ApprovalTier, current int) (label, perm string) {
	for _, t := range required {
		if t.Tier > current {
			return fmt.Sprintf("tier %d (%s)", t.Tier, t.Label), t.RequiredPerm
		}
	}
	return "", ""
}

// ListWaitingApprovals returns every requisition, purchase order and invoice
// waiting on an approval, longest wait first. When mine is given, only the ones
// whose waiting step needs a permission it accepts.
func (p *Procurement) ListWaitingApprovals(ctx context.Context, mine func(perm string) bool) ([]WaitingApproval, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	now := today()
	var out []WaitingApproval

	// Requisitions on the amount bands (those on a desk chain follow below).
	reqTiers, err := p.listApprovalTiersTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT r.id::text, COALESCE(r.doc_no,''), r.title, r.total, r.currency, COALESCE(r.created_at, current_date)::timestamptz,
		       COALESCE((SELECT array_agg(a.tier ORDER BY a.tier) FROM requisition_approvals a WHERE a.requisition_id = r.id AND a.decision = 'approved'), '{}'),
		       (SELECT max(a.decided_at) FROM requisition_approvals a WHERE a.requisition_id = r.id)
		  FROM requisitions r
		 WHERE lower(btrim(r.status)) = 'pending approval'
		   AND NOT EXISTS (SELECT 1 FROM requisition_approval_state s WHERE s.requisition_id = r.id)`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var w WaitingApproval
		var created time.Time
		var done []int32
		var last *time.Time
		if err := rows.Scan(&w.ID, &w.Ref, &w.Title, &w.Amount, &w.Currency, &created, &done, &last); err != nil {
			rows.Close()
			return nil, err
		}
		w.Kind, w.since = "requisition", created
		if last != nil && last.After(created) {
			w.since = *last
		}
		have := make([]int, len(done))
		for i, d := range done {
			have[i] = int(d)
		}
		for _, t := range requiredTiers(reqTiers, w.Amount) {
			if !containsInt(have, t.Tier) {
				w.Step, w.RequiredPerm, w.stepKey = fmt.Sprintf("tier %d (%s)", t.Tier, t.Label), t.RequiredPerm, fmt.Sprintf("tier:%d", t.Tier)
				w.NextLevel, w.NextLevelPerm = nextTierAfter(requiredTiers(reqTiers, w.Amount), t.Tier)
				break
			}
		}
		if w.stepKey == "" {
			w.Step, w.stepKey = "approval", "tier:0"
		}
		out = append(out, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Requisitions on a desk chain: the current desk, and the desk after it.
	rows, err = tx.Query(ctx, `
		SELECT r.id::text, COALESCE(r.doc_no,''), r.title, r.total, r.currency, s.chain_key, s.desk,
		       COALESCE(d.label, s.desk), COALESCE(d.required_perm, ''), s.updated_at,
		       COALESCE(n.label, ''), COALESCE(n.required_perm, '')
		  FROM requisition_approval_state s
		  JOIN requisitions r ON r.id = s.requisition_id
		  LEFT JOIN requisition_approval_desks d ON d.chain_key = s.chain_key AND d.desk = s.desk
		  LEFT JOIN LATERAL (SELECT label, required_perm FROM requisition_approval_desks x
		                      WHERE x.chain_key = s.chain_key AND d.position IS NOT NULL AND x.position > d.position ORDER BY x.position LIMIT 1) n ON true
		 WHERE s.status = 'in_flight'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var w WaitingApproval
		var chain, desk string
		if err := rows.Scan(&w.ID, &w.Ref, &w.Title, &w.Amount, &w.Currency, &chain, &desk, &w.Step, &w.RequiredPerm, &w.since, &w.NextLevel, &w.NextLevelPerm); err != nil {
			rows.Close()
			return nil, err
		}
		w.Kind, w.stepKey = "requisition", "desk:"+chain+":"+desk
		out = append(out, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Purchase orders.
	poTiers, err := p.poApprovalTiers(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, `
		SELECT o.id::text, COALESCE(o.doc_no,''), o.title, o.total, o.currency, COALESCE(o.created_at, current_date)::timestamptz,
		       COALESCE((SELECT array_agg(a.tier ORDER BY a.tier) FROM purchase_order_approvals a WHERE a.po_id = o.id AND a.decision = 'approved' AND a.voided_at IS NULL), '{}'),
		       (SELECT max(GREATEST(a.decided_at, COALESCE(a.voided_at, a.decided_at))) FROM purchase_order_approvals a WHERE a.po_id = o.id)
		  FROM purchase_orders o WHERE lower(btrim(o.status)) = 'pending approval'`)
	if err != nil {
		return nil, err
	}
	type poRow struct {
		w    WaitingApproval
		done []int32
	}
	var pos []poRow
	for rows.Next() {
		var r poRow
		var created time.Time
		var last *time.Time
		if err := rows.Scan(&r.w.ID, &r.w.Ref, &r.w.Title, &r.w.Amount, &r.w.Currency, &created, &r.done, &last); err != nil {
			rows.Close()
			return nil, err
		}
		r.w.Kind, r.w.since = "purchase_order", created
		if last != nil && last.After(created) {
			r.w.since = *last
		}
		pos = append(pos, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range pos {
		w := r.w
		base, err := p.poBaseTotal(ctx, tx, w.ID, w.Amount)
		if err != nil {
			return nil, err
		}
		have := make([]int, len(r.done))
		for i, d := range r.done {
			have[i] = int(d)
		}
		req := requiredTiers(poTiers, base)
		for _, t := range req {
			if !containsInt(have, t.Tier) {
				w.Step, w.RequiredPerm, w.stepKey = fmt.Sprintf("tier %d (%s)", t.Tier, t.Label), t.RequiredPerm, fmt.Sprintf("tier:%d", t.Tier)
				w.NextLevel, w.NextLevelPerm = nextTierAfter(req, t.Tier)
				break
			}
		}
		if w.stepKey == "" {
			w.Step, w.stepKey = "approval", "tier:0"
		}
		out = append(out, w)
	}

	// Invoices: one approval, so there is no next level.
	rows, err = tx.Query(ctx, `
		SELECT i.id::text, COALESCE(i.invoice_no,''), 'Invoice from ' || COALESCE(v.name,''), i.amount, i.currency,
		       COALESCE(i.reviewed_at, i.invoice_date::timestamptz, now())
		  FROM invoices i LEFT JOIN vendors v ON v.id = i.vendor_id
		 WHERE lower(btrim(i.status)) = 'pending approval'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var w WaitingApproval
		if err := rows.Scan(&w.ID, &w.Ref, &w.Title, &w.Amount, &w.Currency, &w.since); err != nil {
			rows.Close()
			return nil, err
		}
		w.Kind, w.Step, w.RequiredPerm, w.stepKey = "invoice", "approval", "procurement.approve_invoice", "approve"
		out = append(out, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	kept := out[:0]
	for _, w := range out {
		w.finish(now)
		if mine != nil && (w.RequiredPerm == "" || !mine(w.RequiredPerm)) {
			continue
		}
		kept = append(kept, w)
	}
	// Longest wait first.
	for i := 1; i < len(kept); i++ {
		for j := i; j > 0 && kept[j].since.Before(kept[j-1].since); j-- {
			kept[j], kept[j-1] = kept[j-1], kept[j]
		}
	}
	return kept, nil
}

// Reminder is an in-app reminder about a document that has waited too long.
type Reminder struct {
	ID           int64     `json:"id"`
	Kind         string    `json:"kind"`
	Ref          string    `json:"ref"`
	Level        string    `json:"level"` // reminder | escalation
	AudiencePerm string    `json:"audiencePerm"`
	Title        string    `json:"title"`
	Body         string    `json:"body"`
	CreatedAt    time.Time `json:"createdAt"`
}

// RunApprovalReminders writes the reminders now due and reports how many. It
// does nothing unless reminders_enabled is on. A waiting step is reminded once
// after reminder_after_days working days (to the holders of its permission)
// and once more after reminder_escalate_days (to the holders of the next
// level's permission); the unique key keeps it from being sent again for the
// same wait. A transaction-scoped advisory lock lets only one running copy of
// the service do this at a time: the others return at once.
func (p *Procurement) RunApprovalReminders(ctx context.Context) (int, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var got bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`, reminderLockKey1, reminderLockKey2).Scan(&got); err != nil {
		return 0, err
	}
	if !got {
		return 0, nil
	}
	on, err := supplierSettingOn(ctx, tx, SettingRemindersOn)
	if err != nil || !on {
		return 0, err
	}
	first, err := supplierSettingInt(ctx, tx, SettingRemindAfterDays)
	if err != nil {
		return 0, err
	}
	second, err := supplierSettingInt(ctx, tx, SettingEscalateAfterDays)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil { // release the lock before the long read
		return 0, err
	}
	return p.writeReminders(ctx, first, second)
}

const reminderLockKey1, reminderLockKey2 int32 = 771928835, 629471903

func (p *Procurement) writeReminders(ctx context.Context, first, second int) (int, error) {
	waiting, err := p.ListWaitingApprovals(ctx, nil)
	if err != nil {
		return 0, err
	}
	// The lock is held for the writes, not the reading: take it again.
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var got bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`, reminderLockKey1, reminderLockKey2).Scan(&got); err != nil || !got {
		return 0, err
	}
	n := 0
	for _, w := range waiting {
		key := w.stepKey + "@" + w.WaitingSince
		label := strings.ReplaceAll(w.Kind, "_", " ")
		if w.WaitingWorkingDays >= first {
			ok, err := p.insertReminder(ctx, tx, w, key, "reminder", w.RequiredPerm,
				fmt.Sprintf("Waiting for approval: %s %s", label, w.Ref),
				fmt.Sprintf("%s %s (%s) has waited %d working days for approval at %s.", strings.ToUpper(label[:1])+label[1:], w.Ref, w.Title, w.WaitingWorkingDays, w.Step))
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
		if w.WaitingWorkingDays >= second && w.NextLevelPerm != "" {
			ok, err := p.insertReminder(ctx, tx, w, key, "escalation", w.NextLevelPerm,
				fmt.Sprintf("Still waiting after %d working days: %s %s", w.WaitingWorkingDays, label, w.Ref),
				fmt.Sprintf("%s %s (%s) has waited %d working days at %s. For your information as %s; this is a reminder and approves nothing.",
					strings.ToUpper(label[:1])+label[1:], w.Ref, w.Title, w.WaitingWorkingDays, w.Step, w.NextLevel))
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
	}
	return n, tx.Commit(ctx)
}

// insertReminder writes the reminder and its in-app notification together, once
// per (document, step and start of wait, level).
func (p *Procurement) insertReminder(ctx context.Context, tx pgx.Tx, w WaitingApproval, key, level, perm, title, body string) (bool, error) {
	ct, err := tx.Exec(ctx, `
		INSERT INTO approval_reminders (kind, doc_id, doc_ref, step_key, level, audience_perm, title, body)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (kind, doc_id, step_key, level) DO NOTHING`,
		w.Kind, w.ID, w.Ref, key, level, perm, title, body)
	if err != nil || ct.RowsAffected() == 0 {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO notifications (event_type, title, body, severity) VALUES ('approval.reminder', $1, $2, 'warning')`, title, body)
	return true, err
}

// ListReminders returns reminders, newest first, for the permissions the caller
// holds (has reports whether it holds one). An empty audience is for everyone.
func (p *Procurement) ListReminders(ctx context.Context, has func(perm string) bool, limit int) ([]Reminder, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := p.pool.Query(ctx, `SELECT id, kind, doc_ref, level, audience_perm, title, body, created_at FROM approval_reminders ORDER BY id DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Reminder{}
	for rows.Next() {
		var r Reminder
		if err := rows.Scan(&r.ID, &r.Kind, &r.Ref, &r.Level, &r.AudiencePerm, &r.Title, &r.Body, &r.CreatedAt); err != nil {
			return nil, err
		}
		if (r.AudiencePerm == "" || has == nil || has(r.AudiencePerm)) && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}
