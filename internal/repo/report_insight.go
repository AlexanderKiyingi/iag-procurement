package repo

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

// SpendInsight is GET /api/v1/reports/spend: what was ordered in a period and
// how well it was bought, computed in SQL over the full tables.
//
// Spend is the value of purchase orders raised in the period, leaving out
// rejected and cancelled ones, in base currency at each order's own rate. An
// invoice is the bill for an order, so it is not added on top. An order whose
// currency has no rate is counted but has no value; UnpricedOrders says how many.
type SpendInsight struct {
	From           string           `json:"from"`
	To             string           `json:"to"`
	Currency       string           `json:"currency"`
	Orders         int              `json:"orders"`
	Spend          float64          `json:"spend"`
	UnpricedOrders int              `json:"unpricedOrders"`
	ByCategory     []SpendGroup     `json:"byCategory"`
	BySupplier     []SpendGroup     `json:"bySupplier"`
	ByDepartment   []SpendGroup     `json:"byDepartment"`
	ByMonth        []SpendGroup     `json:"byMonth"`
	OffContract    ReportCountValue `json:"offContract"`
	// ContractMissed is the part of OffContract bought from a supplier who had
	// a live contract on the day the order was raised.
	ContractMissed     ReportCountValue   `json:"contractMissed"`
	WithoutRequisition ReportCountValue   `json:"withoutRequisition"`
	Savings            SavingsInsight     `json:"savings"`
	CycleTime          CycleTimeInsight   `json:"cycleTime"`
	Approvers          []ApproverWaitTime `json:"approvers"`
}

// SpendGroup is one row of a breakdown. Orders counts orders with anything in
// the group, so an order with two categories is in both rows.
type SpendGroup struct {
	Key    string  `json:"key"`
	Orders int     `json:"orders"`
	Spend  float64 `json:"spend"`
}

// ReportCountValue is a number of orders and their value.
type ReportCountValue struct {
	Orders int     `json:"orders"`
	Value  float64 `json:"value"`
}

// SavingsInsight covers tenders awarded in the period, line by line.
//   - AgainstAverage: the average of the prices quoted, less the price taken.
//     Only lines at least two suppliers priced
//   - AgainstLastPrice: the last price ordered for the same item before the
//     award, less the price taken. Negative when prices rose
type SavingsInsight struct {
	Tenders          int     `json:"tenders"`
	ComparedLines    int     `json:"comparedLines"`
	AgainstAverage   float64 `json:"againstAverage"`
	LastPriceLines   int     `json:"lastPriceLines"`
	AgainstLastPrice float64 `json:"againstLastPrice"`
}

// CycleTimeInsight is average calendar days for the period's orders; null when
// there is nothing to average.
type CycleTimeInsight struct {
	RequestToOrderDays *float64 `json:"requestToOrderDays"`
	OrderToReceiptDays *float64 `json:"orderToReceiptDays"`
}

// ApproverWaitTime is how long documents waited for one person, in average
// calendar days from the step before (or the day it was raised).
type ApproverWaitTime struct {
	Approver    string  `json:"approver"`
	Decisions   int     `json:"decisions"`
	AverageDays float64 `json:"averageDays"`
}

// toBaseSQL converts amount at the latest rate on or before day; NULL when the
// currency has none. base is the base currency parameter.
func toBaseSQL(amount, currency, day, base string) string {
	return `CASE WHEN upper(trim(COALESCE(` + currency + `, ''))) IN ('', ` + base + `) THEN ` + amount + `
		ELSE ` + amount + ` * (SELECT r.rate FROM fx_rates r
			WHERE r.currency = upper(trim(` + currency + `)) AND r.base_currency = ` + base + ` AND r.as_of_date <= ` + day + ` AND r.rate > 0
			ORDER BY r.as_of_date DESC LIMIT 1) END`
}

// spendOrdersSQL is the period's live orders: $1 from, $2 to, $3 base currency.
var spendOrdersSQL = `
	live AS (
		SELECT p.id, p.vendor_id, p.requisition_id, p.created_at,
		       COALESCE(p.contract_id::text, '') <> '' OR COALESCE(p.cm_contract_id, '') <> '' AS on_contract,
		       COALESCE(NULLIF(trim(r.dept), ''), NULLIF(trim(b.dept), ''), '') AS dept,
		       CASE WHEN p.fx_rate_stamped_at IS NOT NULL AND p.fx_rate_to_base > 0
		                 AND upper(trim(COALESCE(p.currency, ''))) NOT IN ('', $3)
		            THEN p.fx_rate_to_base
		            ELSE ` + toBaseSQL("1::numeric", "p.currency", "p.created_at", "$3") + ` END AS rate,
		       p.total
		FROM purchase_orders p
		LEFT JOIN requisitions r ON r.id = p.requisition_id
		LEFT JOIN budgets b ON b.id = p.budget_id
		WHERE p.created_at BETWEEN $1::date AND $2::date
		  AND lower(trim(p.status)) NOT IN ('rejected', 'cancelled', 'canceled')
	)`

// SpendInsight computes the report for orders raised from..to, both included.
func (p *Procurement) SpendInsight(ctx context.Context, from, to time.Time) (*SpendInsight, error) {
	base := BaseCurrency()
	f, t := from.Format("2006-01-02"), to.Format("2006-01-02")
	out := &SpendInsight{From: f, To: t, Currency: base, Approvers: []ApproverWaitTime{}}

	// One snapshot for every figure.
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if err := tx.QueryRow(ctx, `WITH`+spendOrdersSQL+`
		SELECT count(*), COALESCE(SUM(total * rate), 0)::float8, count(*) FILTER (WHERE rate IS NULL),
		       count(*) FILTER (WHERE NOT on_contract), COALESCE(SUM(total * rate) FILTER (WHERE NOT on_contract), 0)::float8,
		       count(*) FILTER (WHERE NOT on_contract AND had), COALESCE(SUM(total * rate) FILTER (WHERE NOT on_contract AND had), 0)::float8,
		       count(*) FILTER (WHERE requisition_id IS NULL), COALESCE(SUM(total * rate) FILTER (WHERE requisition_id IS NULL), 0)::float8
		FROM (SELECT live.*, EXISTS (
				SELECT 1 FROM contracts c WHERE c.vendor_id = live.vendor_id
				  AND (c.start_date IS NULL OR c.start_date <= live.created_at)
				  AND (c.end_date IS NULL OR c.end_date >= live.created_at)
				  AND lower(trim(c.status)) NOT IN ('draft', 'terminated', 'cancelled', 'closed')) AS had
			FROM live) o`, f, t, base,
	).Scan(&out.Orders, &out.Spend, &out.UnpricedOrders, &out.OffContract.Orders, &out.OffContract.Value,
		&out.ContractMissed.Orders, &out.ContractMissed.Value, &out.WithoutRequisition.Orders, &out.WithoutRequisition.Value); err != nil {
		return nil, err
	}

	for _, g := range []struct {
		dest *[]SpendGroup
		sql  string
	}{
		// By line: one order can buy from several categories.
		{&out.ByCategory, `SELECT CASE WHEN pl.item_id IS NULL THEN 'Services' ELSE COALESCE(trim(i.category), '') END AS key, count(DISTINCT live.id), COALESCE(SUM(pl.qty * pl.unit_price * rate), 0)::float8
			FROM live JOIN po_lines pl ON pl.po_id = live.id LEFT JOIN items i ON i.id = pl.item_id GROUP BY 1 ORDER BY 3 DESC, 1`},
		{&out.BySupplier, `SELECT COALESCE(max(v.name), '') AS key, count(*), COALESCE(SUM(total * rate), 0)::float8
			FROM live LEFT JOIN vendors v ON v.id = live.vendor_id GROUP BY live.vendor_id ORDER BY 3 DESC, 1`},
		{&out.ByDepartment, `SELECT dept, count(*), COALESCE(SUM(total * rate), 0)::float8 FROM live GROUP BY 1 ORDER BY 3 DESC, 1`},
		{&out.ByMonth, `SELECT to_char(created_at, 'YYYY-MM'), count(*), COALESCE(SUM(total * rate), 0)::float8 FROM live GROUP BY 1 ORDER BY 1`},
	} {
		rows, err := tx.Query(ctx, `WITH`+spendOrdersSQL+` `+g.sql, f, t, base)
		if err != nil {
			return nil, err
		}
		if *g.dest, err = pgx.CollectRows(rows, pgx.RowToStructByPos[SpendGroup]); err != nil {
			return nil, err
		}
	}

	if err := tx.QueryRow(ctx, `
		WITH priced AS (
			SELECT q.rfq_id, q.id AS quote_id, ql.rfq_line_id, ql.qty, f.awarded_at::date AS day,
			       -- A split tender has a winner per line; otherwise one quote won it all.
			       CASE WHEN f.award_kind = 'split'
			            THEN EXISTS (SELECT 1 FROM rfq_awards a WHERE a.quote_id = q.id AND rl.id = ANY(a.rfq_line_ids))
			            ELSE q.id = f.awarded_quote_id END AS won, rl.item_id,
			       `+toBaseSQL("ql.unit_price", "q.currency", "f.awarded_at::date", "$3")+` AS price
			FROM rfqs f
			JOIN rfq_quotes q ON q.rfq_id = f.id
			JOIN rfq_quote_lines ql ON ql.quote_id = q.id AND NOT ql.no_bid AND ql.unit_price IS NOT NULL
			JOIN rfq_lines rl ON rl.id = ql.rfq_line_id
			WHERE f.awarded_quote_id IS NOT NULL AND f.awarded_at::date BETWEEN $1::date AND $2::date
		),
		lines AS (
			SELECT w.rfq_id, w.price, w.qty, a.avg_price, a.quotes, last.price AS last_price
			FROM priced w
			CROSS JOIN LATERAL (SELECT AVG(price) AS avg_price, count(price) AS quotes FROM priced x WHERE x.rfq_line_id = w.rfq_line_id) a
			LEFT JOIN LATERAL (
				SELECT `+toBaseSQL("pl.unit_price", "po.currency", "po.created_at", "$3")+` AS price
				FROM po_lines pl JOIN purchase_orders po ON po.id = pl.po_id
				WHERE pl.item_id = w.item_id AND po.created_at < w.day
				  AND lower(trim(po.status)) NOT IN ('draft', 'pending approval', 'rejected', 'cancelled', 'canceled')
				ORDER BY po.created_at DESC, pl.id DESC LIMIT 1) last ON TRUE
			WHERE w.won AND w.price IS NOT NULL
		)
		SELECT count(DISTINCT rfq_id), count(*) FILTER (WHERE quotes > 1),
		       COALESCE(SUM((avg_price - price) * qty) FILTER (WHERE quotes > 1), 0)::float8,
		       count(last_price), COALESCE(SUM((last_price - price) * qty), 0)::float8
		FROM lines`, f, t, base,
	).Scan(&out.Savings.Tenders, &out.Savings.ComparedLines, &out.Savings.AgainstAverage,
		&out.Savings.LastPriceLines, &out.Savings.AgainstLastPrice); err != nil {
		return nil, err
	}

	if err := tx.QueryRow(ctx, `WITH`+spendOrdersSQL+`
		SELECT AVG(live.created_at - r.created_at)::float8, AVG(g.first - live.created_at)::float8
		FROM live
		LEFT JOIN requisitions r ON r.id = live.requisition_id AND r.backfilled_at IS NULL
		LEFT JOIN LATERAL (SELECT MIN(received_date) AS first FROM grns
			WHERE po_id = live.id AND lower(trim(status)) IN ('posted', 'received')) g ON TRUE
		WHERE $3::text IS NOT NULL`, f, t, base,
	).Scan(&out.CycleTime.RequestToOrderDays, &out.CycleTime.OrderToReceiptDays); err != nil {
		return nil, err
	}

	// Each decision waited since the one before it on the same document.
	rows, err := tx.Query(ctx, `
		WITH d AS (
			SELECT a.actor, a.decided_at::date AS day, r.created_at AS raised, 'r' || r.id AS doc, a.decided_at AS at
			FROM requisition_approvals a JOIN requisitions r ON r.id = a.requisition_id WHERE r.backfilled_at IS NULL
			UNION ALL
			SELECT s.actor, s.acted_at::date, r.created_at, 'r' || r.id, s.acted_at
			FROM requisition_approval_steps s JOIN requisitions r ON r.id = s.requisition_id WHERE r.backfilled_at IS NULL
			UNION ALL
			SELECT a.actor, a.decided_at::date, p.created_at, 'p' || p.id, a.decided_at
			FROM purchase_order_approvals a JOIN purchase_orders p ON p.id = a.po_id
		),
		w AS (SELECT actor, day, GREATEST(day - COALESCE(LAG(day) OVER (PARTITION BY doc ORDER BY at), raised), 0) AS days FROM d)
		SELECT max(trim(actor)), count(*), AVG(days)::float8 FROM w
		WHERE day BETWEEN $1::date AND $2::date AND trim(actor) <> '' GROUP BY lower(trim(actor)) ORDER BY 3 DESC, 1`, f, t)
	if err != nil {
		return nil, err
	}
	if out.Approvers, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ApproverWaitTime]); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// SupplierScore is one supplier's last twelve months, out of 100. A measure
// with too little behind it is null and left out of the score. Fewer than
// MinScoredDeliveries deliveries gives no score at all: "not enough data" is
// not a low score.
type SupplierScore struct {
	VendorID string `json:"vendorId"`
	Name     string `json:"name"`
	// Deliveries is posted receipts on orders with an expected date.
	Deliveries      int      `json:"deliveries"`
	OnTime          *float64 `json:"onTime"`
	Quality         *float64 `json:"quality"`
	InvoiceAccuracy *float64 `json:"invoiceAccuracy"`
	QuoteResponse   *float64 `json:"quoteResponse"`
	Score           *float64 `json:"score"`
	// Low marks a score under LowSupplierScore. It is a warning when ordering;
	// suspending a supplier stays a person's decision.
	Low bool `json:"low"`
}

const (
	MinScoredDeliveries = 3
	LowSupplierScore    = 60.0
)

// supplierScore weighs the measures there are: delivery 40, quality 30,
// invoices 20, answering tenders 10.
func supplierScore(s *SupplierScore) {
	if s.Deliveries < MinScoredDeliveries {
		return
	}
	var sum, weight float64
	for _, m := range []struct {
		v *float64
		w float64
	}{{s.OnTime, 40}, {s.Quality, 30}, {s.InvoiceAccuracy, 20}, {s.QuoteResponse, 10}} {
		if m.v != nil {
			sum += *m.v * m.w
			weight += m.w
		}
	}
	if weight == 0 {
		return
	}
	score := math.Round(sum/weight*10) / 10
	s.Score, s.Low = &score, score < LowSupplierScore
}

// SupplierScores scores every supplier with activity in the year to today.
//   - On time: receipts on or before the order's expected date
//   - Quality: the acceptance rate quality control last reported
//   - Invoice accuracy: invoices that matched; ones still waiting for goods
//     or with no order are not counted either way
//   - Quote response: closed tenders they were invited to and answered
func (p *Procurement) SupplierScores(ctx context.Context, today time.Time) ([]SupplierScore, error) {
	rows, err := p.pool.Query(ctx, `
		WITH rec AS (
			SELECT g.vendor_id, count(*)::int AS n, AVG((g.received_date <= p.expected_date)::int) * 100 AS pct
			FROM grns g JOIN purchase_orders p ON p.id = g.po_id
			WHERE lower(trim(g.status)) IN ('posted', 'received') AND p.expected_date IS NOT NULL
			  AND g.received_date BETWEEN $1::date - 365 AND $1::date GROUP BY 1),
		inv AS (
			SELECT vendor_id, AVG((lower(trim(match_status)) = 'matched')::int) * 100 AS pct
			FROM invoices
			WHERE invoice_date BETWEEN $1::date - 365 AND $1::date
			  AND lower(trim(match_status)) NOT IN ('', 'no po', 'pending grn')
			  AND lower(trim(status)) NOT IN ('cancelled', 'canceled', 'void') GROUP BY 1),
		ans AS (
			SELECT i.vendor_id, AVG((EXISTS (SELECT 1 FROM rfq_quotes q WHERE q.rfq_id = f.id AND q.vendor_id = i.vendor_id))::int) * 100 AS pct
			FROM rfqs f CROSS JOIN LATERAL unnest(f.invited_vendor_ids) AS i(vendor_id)
			WHERE f.created_at >= $1::date - 365 AND lower(trim(f.status)) <> 'cancelled'
			  AND (f.awarded_at IS NOT NULL OR f.due_date < $1::date) GROUP BY 1)
		SELECT v.id::text, v.name, COALESCE(rec.n, 0), round(rec.pct, 1)::float8, v.qc_acceptance_rate,
		       round(inv.pct, 1)::float8, round(ans.pct, 1)::float8
		FROM vendors v
		LEFT JOIN rec ON rec.vendor_id = v.id LEFT JOIN inv ON inv.vendor_id = v.id LEFT JOIN ans ON ans.vendor_id = v.id
		WHERE rec.n IS NOT NULL OR inv.pct IS NOT NULL OR ans.pct IS NOT NULL
		ORDER BY v.name, v.id`, today.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s SupplierScore, err error) {
		if err = r.Scan(&s.VendorID, &s.Name, &s.Deliveries, &s.OnTime, &s.Quality, &s.InvoiceAccuracy, &s.QuoteResponse); err == nil {
			supplierScore(&s)
		}
		return
	})
}
