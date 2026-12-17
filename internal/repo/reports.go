package repo

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReportsSummary is GET /api/v1/reports/summary: one year of procurement
// figures computed in SQL over the full tables (never a paginated list).
//
// Money is a plain number in base currency (Currency), the unit budgets are
// kept in. A PO total converts at its frozen FX rate (fx_rate_stamped_at), else
// at the latest fx_rates row on or before today; a foreign-currency PO with no
// rate on file counts in every count but adds nothing to a value.
//
// "Today" is the caller-supplied business date (Africa/Kampala).
//
// Year filter, by each record's natural date:
//   - budgets: the year of period_end, else the first four-digit year in period
//     ("FY2026", "2026-05"); envelopes with neither are left out
//   - requisitions / purchase orders: created_at
//   - invoices: invoice_date
//   - goods receipts: received_date
//
// Contracts ending in 60 days is forward-looking from today and ignores year.
type ReportsSummary struct {
	Year                  int                    `json:"year"`
	Currency              string                 `json:"currency"`
	Budget                ReportBudgetTotals     `json:"budget"`
	RequisitionsByStatus  []ReportStatusCount    `json:"requisitionsByStatus"`
	OrdersByPaymentStatus []ReportPaymentStatus  `json:"ordersByPaymentStatus"`
	BudgetsByDepartment   []ReportDepartmentLine `json:"budgetsByDepartment"`
	Suppliers             []ReportSupplier       `json:"suppliers"`
	KPIs                  ReportKPIs             `json:"kpis"`
}

// ReportBudgetTotals sums the year's envelopes. Committed is pre_committed
// (approved requisitions) plus committed (raised POs); Remaining is
// Allocated - Committed - Spent, the same rule as each envelope's remaining.
type ReportBudgetTotals struct {
	Allocated float64 `json:"allocated"`
	Committed float64 `json:"committed"`
	Spent     float64 `json:"spent"`
	Remaining float64 `json:"remaining"`
}

// ReportStatusCount counts the year's requisitions per status. Statuses are
// case-folded and title-cased ("approved" from the desk chain and "Approved"
// from the tier engine are one bucket: "Approved").
type ReportStatusCount struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

// ReportPaymentStatus counts the year's purchase orders, and sums their base
// value, per payment_status. Rejected and cancelled orders are left out.
type ReportPaymentStatus struct {
	PaymentStatus string  `json:"paymentStatus"`
	Count         int     `json:"count"`
	Value         float64 `json:"value"`
}

// ReportDepartmentLine is the year's envelopes per department and budget line.
// Code is the finance account code for finance-mirrored envelopes (their own
// codes embed the month, which would split one line twelve ways), else the
// envelope code. Committed and Remaining follow ReportBudgetTotals.
type ReportDepartmentLine struct {
	Department string  `json:"department"`
	Code       string  `json:"code"`
	Allocated  float64 `json:"allocated"`
	Committed  float64 `json:"committed"`
	Spent      float64 `json:"spent"`
	Remaining  float64 `json:"remaining"`
}

// ReportSupplier is one vendor with activity in the year, ordered by value.
//   - Orders / OrderedValue: the year's POs, excluding rejected and cancelled
//   - OverdueOrders: of those, Approved or Ordered with expected_date before today
//   - InvoicesOnHold: the year's invoices with status On Hold
//   - OnTimeReceipts / LateReceipts: the year's posted GRNs against a PO with an
//     expected date, received on/before it vs after it (GRNs whose PO has no
//     expected date count as neither)
type ReportSupplier struct {
	VendorID       string  `json:"vendorId"`
	Name           string  `json:"name"`
	Orders         int     `json:"orders"`
	OrderedValue   float64 `json:"orderedValue"`
	OverdueOrders  int     `json:"overdueOrders"`
	InvoicesOnHold int     `json:"invoicesOnHold"`
	OnTimeReceipts int     `json:"onTimeReceipts"`
	LateReceipts   int     `json:"lateReceipts"`
}

// ReportKPIs, all over the year's records (0 when there is nothing to divide):
//   - CompetitiveRate: share (0..1) of the year's requisitions that went
//     forward (not Draft, Rejected or Cancelled) with at least one RFQ that
//     invited two or more vendors
//   - InvoiceExceptionRate: share (0..1) of the year's invoices whose match
//     status is not Matched, or whose status is On Hold or Disputed
//   - OverdueOrders: the year's POs that are Approved or Ordered with
//     expected_date before today
//   - AvgOpenRequisitionAgeDays: mean days from created_at to today over the
//     year's requisitions still open (not Ordered, Closed, Rejected, Cancelled)
//   - ContractsEndingIn60Days: contracts whose end_date falls in
//     [today, today+60] and that are not Expired, Terminated, Cancelled or
//     Closed (not year-filtered)
//   - PlannedRequisitions / UnplannedRequisitions: the year's requisitions
//     that went forward (not Draft, Rejected or Cancelled), with and without a
//     procurement plan item (migration 045). Linking is optional, so the
//     unplanned count is what bought outside the plan.
type ReportKPIs struct {
	CompetitiveRate           float64 `json:"competitiveRate"`
	InvoiceExceptionRate      float64 `json:"invoiceExceptionRate"`
	OverdueOrders             int     `json:"overdueOrders"`
	AvgOpenRequisitionAgeDays float64 `json:"avgOpenRequisitionAgeDays"`
	ContractsEndingIn60Days   int     `json:"contractsEndingIn60Days"`
	PlannedRequisitions       int     `json:"plannedRequisitions"`
	UnplannedRequisitions     int     `json:"unplannedRequisitions"`
}

// budgetYearSQL is an envelope's year (see ReportsSummary).
const budgetYearSQL = `COALESCE(EXTRACT(YEAR FROM period_end)::int, NULLIF(substring(period from '\d{4}'), '')::int)`

// poBaseSQL is the year's purchase orders ($1 year, $2 base currency, $3 today)
// with their total in base currency (NULL when no rate is known).
const poBaseSQL = `
	po AS (
		SELECT p.id, p.vendor_id::text AS vendor_id, lower(trim(p.status)) AS st,
		       COALESCE(NULLIF(trim(p.payment_status), ''), 'Not Issued') AS pay,
		       p.expected_date,
		       CASE
		           WHEN upper(trim(COALESCE(p.currency, ''))) IN ('', $2) THEN p.total
		           WHEN p.fx_rate_stamped_at IS NOT NULL AND p.fx_rate_to_base > 0 THEN p.total * p.fx_rate_to_base
		           ELSE p.total * (
		               SELECT r.rate FROM fx_rates r
		               WHERE r.currency = upper(trim(p.currency)) AND r.base_currency = $2
		                 AND r.as_of_date <= $3::date AND r.rate > 0
		               ORDER BY r.as_of_date DESC LIMIT 1)
		       END AS base_total
		FROM purchase_orders p
		WHERE EXTRACT(YEAR FROM p.created_at)::int = $1
	),
	live AS (SELECT * FROM po WHERE st NOT IN ('rejected', 'cancelled'))`

// ReportsSummary computes the summary for year as of today.
func (p *Procurement) ReportsSummary(ctx context.Context, year int, today time.Time) (*ReportsSummary, error) {
	base := BaseCurrency()
	day := today.Format("2006-01-02")
	out := &ReportsSummary{
		Year:                  year,
		Currency:              base,
		RequisitionsByStatus:  []ReportStatusCount{},
		OrdersByPaymentStatus: []ReportPaymentStatus{},
		BudgetsByDepartment:   []ReportDepartmentLine{},
		Suppliers:             []ReportSupplier{},
	}

	// One snapshot for every figure.
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Budget totals.
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(allocated), 0)::float8,
		       COALESCE(SUM(pre_committed + committed), 0)::float8,
		       COALESCE(SUM(spent), 0)::float8
		FROM budgets WHERE `+budgetYearSQL+` = $1`, year,
	).Scan(&out.Budget.Allocated, &out.Budget.Committed, &out.Budget.Spent); err != nil {
		return nil, err
	}
	out.Budget.Remaining = out.Budget.Allocated - out.Budget.Committed - out.Budget.Spent

	// Budgets by department and line.
	{
		rows, err := tx.Query(ctx, `
			SELECT dept, CASE WHEN account_code <> '' THEN account_code ELSE code END AS line,
			       COALESCE(SUM(allocated), 0)::float8,
			       COALESCE(SUM(pre_committed + committed), 0)::float8,
			       COALESCE(SUM(spent), 0)::float8
			FROM budgets WHERE `+budgetYearSQL+` = $1
			GROUP BY 1, 2 ORDER BY 1, 2`, year)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var l ReportDepartmentLine
			if err := rows.Scan(&l.Department, &l.Code, &l.Allocated, &l.Committed, &l.Spent); err != nil {
				rows.Close()
				return nil, err
			}
			l.Remaining = l.Allocated - l.Committed - l.Spent
			out.BudgetsByDepartment = append(out.BudgetsByDepartment, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Requisitions by status.
	{
		rows, err := tx.Query(ctx, `
			SELECT initcap(lower(trim(status))), count(*)::int
			FROM requisitions WHERE EXTRACT(YEAR FROM created_at)::int = $1
			GROUP BY 1 ORDER BY 2 DESC, 1`, year)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s ReportStatusCount
			if err := rows.Scan(&s.Status, &s.Count); err != nil {
				rows.Close()
				return nil, err
			}
			out.RequisitionsByStatus = append(out.RequisitionsByStatus, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Orders by payment status.
	{
		rows, err := tx.Query(ctx, `WITH`+poBaseSQL+`
			SELECT pay, count(*)::int, COALESCE(SUM(base_total), 0)::float8
			FROM live GROUP BY 1 ORDER BY 2 DESC, 1`, year, base, day)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s ReportPaymentStatus
			if err := rows.Scan(&s.PaymentStatus, &s.Count, &s.Value); err != nil {
				rows.Close()
				return nil, err
			}
			out.OrdersByPaymentStatus = append(out.OrdersByPaymentStatus, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Suppliers.
	{
		rows, err := tx.Query(ctx, `WITH`+poBaseSQL+`,
			ord AS (
				SELECT vendor_id, count(*)::int AS orders, COALESCE(SUM(base_total), 0) AS val,
				       (count(*) FILTER (WHERE st IN ('approved', 'ordered') AND expected_date < $3::date))::int AS overdue
				FROM live GROUP BY vendor_id),
			inv AS (
				SELECT vendor_id::text AS vendor_id, count(*)::int AS on_hold
				FROM invoices
				WHERE EXTRACT(YEAR FROM invoice_date)::int = $1 AND lower(trim(status)) = 'on hold'
				GROUP BY 1),
			rec AS (
				SELECT g.vendor_id::text AS vendor_id,
				       (count(*) FILTER (WHERE g.received_date <= p.expected_date))::int AS on_time,
				       (count(*) FILTER (WHERE g.received_date > p.expected_date))::int AS late
				FROM grns g JOIN purchase_orders p ON p.id = g.po_id
				WHERE lower(trim(g.status)) = 'posted' AND p.expected_date IS NOT NULL
				  AND EXTRACT(YEAR FROM g.received_date)::int = $1
				GROUP BY 1),
			ids AS (SELECT vendor_id FROM ord UNION SELECT vendor_id FROM inv UNION SELECT vendor_id FROM rec)
			SELECT ids.vendor_id, COALESCE(v.name, ''),
			       COALESCE(o.orders, 0), COALESCE(o.val, 0)::float8, COALESCE(o.overdue, 0),
			       COALESCE(i.on_hold, 0), COALESCE(r.on_time, 0), COALESCE(r.late, 0)
			FROM ids
			LEFT JOIN vendors v ON v.id::text = ids.vendor_id
			LEFT JOIN ord o ON o.vendor_id = ids.vendor_id
			LEFT JOIN inv i ON i.vendor_id = ids.vendor_id
			LEFT JOIN rec r ON r.vendor_id = ids.vendor_id
			ORDER BY 4 DESC, 2, 1`, year, base, day)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s ReportSupplier
			if err := rows.Scan(&s.VendorID, &s.Name, &s.Orders, &s.OrderedValue, &s.OverdueOrders,
				&s.InvoicesOnHold, &s.OnTimeReceipts, &s.LateReceipts); err != nil {
				rows.Close()
				return nil, err
			}
			out.Suppliers = append(out.Suppliers, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// KPIs.
	k := &out.KPIs
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(
		         (count(*) FILTER (WHERE EXISTS (
		             SELECT 1 FROM rfqs q
		             WHERE q.requisition_id = r.id AND cardinality(q.invited_vendor_ids) >= 2)))::float8
		         / NULLIF(count(*), 0), 0)
		FROM requisitions r
		WHERE EXTRACT(YEAR FROM r.created_at)::int = $1
		  AND lower(trim(r.status)) NOT IN ('draft', 'rejected', 'cancelled')`, year,
	).Scan(&k.CompetitiveRate); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(
		         (count(*) FILTER (WHERE lower(trim(match_status)) <> 'matched'
		                              OR lower(trim(status)) IN ('on hold', 'disputed')))::float8
		         / NULLIF(count(*), 0), 0)
		FROM invoices WHERE EXTRACT(YEAR FROM invoice_date)::int = $1`, year,
	).Scan(&k.InvoiceExceptionRate); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `WITH`+poBaseSQL+`
		SELECT count(*)::int FROM live WHERE st IN ('approved', 'ordered') AND expected_date < $3::date`,
		year, base, day,
	).Scan(&k.OverdueOrders); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(AVG($2::date - created_at), 0)::float8
		FROM requisitions
		WHERE EXTRACT(YEAR FROM created_at)::int = $1
		  AND lower(trim(status)) NOT IN ('ordered', 'closed', 'rejected', 'cancelled')`, year, day,
	).Scan(&k.AvgOpenRequisitionAgeDays); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT count(*)::int FROM contracts
		WHERE end_date BETWEEN $1::date AND $1::date + 60
		  AND lower(trim(status)) NOT IN ('expired', 'terminated', 'cancelled', 'closed')`, day,
	).Scan(&k.ContractsEndingIn60Days); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE plan_item_id IS NOT NULL)::int,
		       count(*) FILTER (WHERE plan_item_id IS NULL)::int
		FROM requisitions
		WHERE EXTRACT(YEAR FROM created_at)::int = $1
		  AND lower(trim(status)) NOT IN ('draft', 'rejected', 'cancelled')`, year,
	).Scan(&k.PlannedRequisitions, &k.UnplannedRequisitions); err != nil {
		return nil, err
	}

	return out, tx.Commit(ctx)
}
