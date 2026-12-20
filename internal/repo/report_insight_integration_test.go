package repo

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSpendInsight(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	t.Setenv("PROCUREMENT_BASE_CURRENCY", "UGX")
	cleanReportRows(t, ctx, pool)
	t.Cleanup(func() { cleanReportRows(t, context.Background(), pool) })
	f := reportFixture{t: t, ctx: ctx, pool: pool}

	vendor := func(name string) string {
		return f.id(`INSERT INTO vendors (name) VALUES ($1)`, name+uuid.NewString())
	}
	item := func(category string) string {
		return f.id(`INSERT INTO items (sku, name, category) VALUES ($1, 'RPT item', $2)`, uuid.NewString(), category)
	}
	line := func(po, item string, qty, price float64) {
		f.id(`INSERT INTO po_lines (po_id, item_id, qty, unit_price) VALUES ($1, $2, $3, $4)`, po, item, qty, price)
	}
	a, b := vendor("RPT A"), vendor("RPT B")
	beans, fuel := item("RPT Beans"), item("RPT Fuel")

	// The last price paid for beans, before the period.
	before := f.po(a, "Received", "Paid", "2092-12-01", "", "UGX", 120, 0)
	line(before, beans, 10, 12)

	// 2093: A with two categories and a requisition; B in dollars at a frozen
	// rate, off a contract it has; one with no rate; a cancelled one.
	req := f.req("Ordered", "2093-01-05")
	o1 := f.po(a, "Received", "Not Issued", "2093-01-10", "2093-01-20", "UGX", 150, 0)
	line(o1, beans, 10, 10)
	line(o1, fuel, 5, 10)
	if _, err := pool.Exec(ctx, `UPDATE purchase_orders SET requisition_id = $2 WHERE id = $1`, o1, req); err != nil {
		t.Fatal(err)
	}
	f.id(`INSERT INTO grns (po_id, vendor_id, status, received_date) VALUES ($1, $2, 'Posted', '2093-01-14')`, o1, a)
	f.id(`INSERT INTO grns (po_id, vendor_id, status, received_date) VALUES ($1, $2, 'Posted', '2093-01-30')`, o1, a)
	line(f.po(b, "Approved", "Not Issued", "2093-02-10", "", "USD", 2, 3500), beans, 1, 2)
	f.id(`INSERT INTO contracts (vendor_id, title, start_date, end_date, status) VALUES ($1, 'RPT-contract', '2093-01-01', '2093-12-31', 'Active')`, b)
	f.po(b, "Approved", "Not Issued", "2093-03-10", "", "XTS", 9, 0)
	f.po(a, "Cancelled", "Not Issued", "2093-03-10", "", "UGX", 999, 0)
	// An invoice for an order is not more spend.
	f.id(`INSERT INTO invoices (invoice_no, vendor_id, po_id, amount, status, invoice_date) VALUES ('RPT-'||gen_random_uuid(), $1, $2, 150, 'Approved', '2093-01-20')`, a, o1)

	// A tender won at 10 against 10 and 14, last paid 12, for 10 units.
	rfq := f.id(`INSERT INTO rfqs (title, status, invited_vendor_ids, awarded_at) VALUES ('RPT-rfq', 'Awarded', ARRAY[$1, $2]::uuid[], '2093-01-09')`, a, b)
	rl := f.id(`INSERT INTO rfq_lines (rfq_id, line_no, item_id, description, qty) VALUES ($1, 1, $2, 'Beans', 10)`, rfq, beans)
	quote := func(v string, price float64) string {
		q := f.id(`INSERT INTO rfq_quotes (rfq_id, vendor_id, amount, currency) VALUES ($1, $2, $3, 'UGX')`, rfq, v, price*10)
		f.id(`INSERT INTO rfq_quote_lines (quote_id, rfq_line_id, unit_price, qty) VALUES ($1, $2, $3, 10)`, q, rl, price)
		return q
	}
	won := quote(a, 10)
	quote(b, 14)
	if _, err := pool.Exec(ctx, `UPDATE rfqs SET awarded_quote_id = $2 WHERE id = $1`, rfq, won); err != nil {
		t.Fatal(err)
	}
	// Approvals: two days for the first, three more for the second.
	one, two := "rpt1-"+uuid.NewString(), "rpt2-"+uuid.NewString()
	f.id(`INSERT INTO requisition_approvals (requisition_id, tier, actor, decision, decided_at) VALUES ($1, 1, $2, 'approved', '2093-01-07 09:00Z')`, req, one)
	f.id(`INSERT INTO requisition_approvals (requisition_id, tier, actor, decision, decided_at) VALUES ($1, 2, $2, 'approved', '2093-01-10 09:00Z')`, req, two)

	day := func(m time.Month, d int) time.Time { return time.Date(2093, m, d, 0, 0, 0, 0, time.UTC) }
	r, err := p.SpendInsight(ctx, day(1, 1), day(12, 31))
	if err != nil {
		t.Fatal(err)
	}
	if r.Orders != 3 || !near(r.Spend, 7150) || r.UnpricedOrders != 1 {
		t.Errorf("totals = %d %.2f unpriced %d", r.Orders, r.Spend, r.UnpricedOrders)
	}
	if len(r.ByCategory) != 2 || r.ByCategory[0] != (SpendGroup{"RPT Beans", 2, 7100}) || r.ByCategory[1] != (SpendGroup{"RPT Fuel", 1, 50}) {
		t.Errorf("category = %+v", r.ByCategory)
	}
	if len(r.BySupplier) != 2 || r.BySupplier[0].Orders != 2 || !near(r.BySupplier[0].Spend, 7000) {
		t.Errorf("supplier = %+v", r.BySupplier)
	}
	if len(r.ByMonth) != 3 || r.ByMonth[0] != (SpendGroup{"2093-01", 1, 150}) {
		t.Errorf("month = %+v", r.ByMonth)
	}
	if len(r.ByDepartment) != 2 || r.ByDepartment[1] != (SpendGroup{"Ops", 1, 150}) {
		t.Errorf("department = %+v", r.ByDepartment)
	}
	if r.OffContract != (ReportCountValue{3, 7150}) || r.ContractMissed != (ReportCountValue{2, 7000}) || r.WithoutRequisition != (ReportCountValue{2, 7000}) {
		t.Errorf("controls = %+v %+v %+v", r.OffContract, r.ContractMissed, r.WithoutRequisition)
	}
	if r.Savings != (SavingsInsight{1, 1, 20, 1, 20}) {
		t.Errorf("savings = %+v", r.Savings)
	}
	if c := r.CycleTime; c.RequestToOrderDays == nil || *c.RequestToOrderDays != 5 || c.OrderToReceiptDays == nil || *c.OrderToReceiptDays != 4 {
		t.Errorf("cycle = %+v", c)
	}
	if len(r.Approvers) != 2 || r.Approvers[0] != (ApproverWaitTime{two, 1, 3}) || r.Approvers[1] != (ApproverWaitTime{one, 1, 2}) {
		t.Errorf("approvers = %+v", r.Approvers)
	}
	empty, err := p.SpendInsight(ctx, time.Date(2094, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2094, 2, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || empty.Orders != 0 || empty.ByCategory == nil || empty.CycleTime.RequestToOrderDays != nil {
		t.Errorf("empty = %+v %v", empty, err)
	}
}

func TestSupplierScores(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	cleanReportRows(t, ctx, pool)
	t.Cleanup(func() { cleanReportRows(t, context.Background(), pool) })
	f := reportFixture{t: t, ctx: ctx, pool: pool}
	vendor := func(qc any) string {
		return f.id(`INSERT INTO vendors (name, qc_acceptance_rate) VALUES ($1, $2)`, "RPT "+uuid.NewString(), qc)
	}
	deliver := func(v string, days ...string) {
		for _, d := range days {
			po := f.po(v, "Received", "Paid", "2095-01-01", "2095-02-10", "UGX", 1, 0)
			f.id(`INSERT INTO grns (po_id, vendor_id, status, received_date) VALUES ($1, $2, 'Posted', $3::date)`, po, v, d)
		}
	}
	// Good has three on-time deliveries and quality 90: (100*40 + 90*30) / 70.
	good, poor, fresh := vendor(90.0), vendor(nil), vendor(nil)
	deliver(good, "2095-02-01", "2095-02-10", "2095-02-03")
	deliver(poor, "2095-02-11", "2095-03-01", "2095-02-01", "2095-02-20")
	deliver(fresh, "2095-02-28")
	// Poor answered one of two closed tenders; an open one does not count yet.
	for i, due := range []string{"2095-01-15", "2095-01-16", "2095-12-31"} {
		rfq := f.id(`INSERT INTO rfqs (title, status, created_at, due_date, invited_vendor_ids) VALUES ('RPT-rfq', 'Open', '2095-01-02', $1::date, ARRAY[$2]::uuid[])`, due, poor)
		if i == 0 {
			f.id(`INSERT INTO rfq_quotes (rfq_id, vendor_id, amount, currency) VALUES ($1, $2, 1, 'UGX')`, rfq, poor)
		}
	}
	// Waiting for goods says nothing about accuracy.
	for _, m := range []string{"Matched", "Amount variance", "Pending GRN"} {
		f.id(`INSERT INTO invoices (invoice_no, vendor_id, amount, status, match_status, invoice_date) VALUES ('RPT-'||gen_random_uuid(), $1, 1, 'Pending Approval', $2, '2095-02-01')`, poor, m)
	}
	all, err := p.SupplierScores(ctx, time.Date(2095, 3, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]SupplierScore{}
	for _, s := range all {
		by[s.VendorID] = s
	}
	if s := by[good]; s.Score == nil || *s.Score != 95.7 || s.Low {
		t.Errorf("good = %+v", s)
	}
	// On time 25, invoices 50, answers 50: (25*40 + 50*20 + 50*10) / 70.
	if s := by[poor]; s.Score == nil || *s.Score != 35.7 || !s.Low || *s.InvoiceAccuracy != 50 || *s.QuoteResponse != 50 || s.Quality != nil {
		t.Errorf("poor = %+v", s)
	}
	if s, ok := by[fresh]; !ok || s.Score != nil || s.Low || s.Deliveries != 1 {
		t.Errorf("fresh = %+v", s)
	}
}
