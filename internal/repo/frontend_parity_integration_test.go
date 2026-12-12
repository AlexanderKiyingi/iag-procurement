package repo

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Database-backed coverage for migration 044 (requisition work assignment, PO
// payment terms) and the reports summary. Requires TEST_DATABASE_URL; skipped
// otherwise, like every DB test in this package.

func strp(s string) *string { return &s }

func dayp(s string) **time.Time {
	t, _ := time.Parse("2006-01-02", s)
	tp := &t
	return &tp
}

func TestRequisitionAssignmentRoundTrip(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	actor := "buyer-" + uuid.NewString()
	budget, err := p.CreateBudget(ctx, "ASG-"+uuid.NewString(), "FYTEST", 1_000_000, "Ops", actor)
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	title := "Assign " + uuid.NewString()

	// Create carries the assignment.
	req, err := p.CreateRequisition(ctx, title, "Ops", actor, "Medium", "", nil, 10, "", budget.ID, "", actor,
		RequisitionAssignment{Buyer: strp("alice@iag"), NextAction: strp("Chase quotes"), NextActionDue: dayp("2026-12-20")})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if req.Buyer != "alice@iag" || req.NextAction != "Chase quotes" || req.NextActionDue != "2026-12-20" {
		t.Fatalf("create returned %q / %q / %q", req.Buyer, req.NextAction, req.NextActionDue)
	}

	// Assignment is editable after approval: it is not an approval.
	if _, err := pool.Exec(ctx, `UPDATE requisitions SET status = 'Approved' WHERE id = $1`, req.ID); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// Only buyer present: the other two are left alone.
	r, err := p.UpdateRequisition(ctx, req.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, actor,
		RequisitionAssignment{Buyer: strp("bob@iag")})
	if err != nil {
		t.Fatalf("patch buyer: %v", err)
	}
	if r.Buyer != "bob@iag" || r.NextAction != "Chase quotes" || r.NextActionDue != "2026-12-20" || r.Status != "Approved" {
		t.Fatalf("after buyer patch: %+v", r)
	}
	// Explicit "" / nil date clears.
	var noDay *time.Time
	r, err = p.UpdateRequisition(ctx, req.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, actor,
		RequisitionAssignment{NextAction: strp(""), NextActionDue: &noDay})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if r.Buyer != "bob@iag" || r.NextAction != "" || r.NextActionDue != "" {
		t.Fatalf("after clear: %q / %q / %q", r.Buyer, r.NextAction, r.NextActionDue)
	}
	var nextNull, dueNull bool
	if err := pool.QueryRow(ctx, `SELECT next_action IS NULL, next_action_due IS NULL FROM requisitions WHERE id = $1`, req.ID).
		Scan(&nextNull, &dueNull); err != nil || !nextNull || !dueNull {
		t.Fatalf("cleared columns should be NULL: %v %v %v", nextNull, dueNull, err)
	}
	// An update with no assignment leaves it alone.
	if r, err = p.UpdateRequisition(ctx, req.ID, strp(title+" (renamed)"), nil, nil, nil, nil, nil, nil, nil, nil, actor); err != nil || r.Buyer != "bob@iag" {
		t.Fatalf("plain update: %v %+v", err, r)
	}

	// Every read path returns it.
	list, err := p.ListRequisitions(ctx, 10, 0, title)
	if err != nil || len(list) != 1 || list[0].Buyer != "bob@iag" {
		t.Fatalf("list: %v %+v", err, list)
	}
	seed, err := NewSeed(pool).Load(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	found := false
	for _, s := range seed.Requisitions {
		if s.ID == req.ID {
			found = s.Buyer == "bob@iag"
		}
	}
	if !found {
		t.Fatalf("seed did not carry the buyer")
	}
}

func TestPOPaymentTermsOnPatchAndAward(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	_, _, _, poID := receivingFixture(t, p, ctx, 100)
	actor := "buyer-" + uuid.NewString()

	po, err := p.UpdatePurchaseOrder(ctx, poID, nil, nil, nil, nil, nil, nil, nil, nil, actor,
		POPaymentTerms{Terms: strp("Net 30"), Method: strp("Bank transfer")})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if po.PaymentTerms != "Net 30" || po.PaymentMethod != "Bank transfer" {
		t.Fatalf("patch returned %q / %q", po.PaymentTerms, po.PaymentMethod)
	}
	po, err = p.UpdatePurchaseOrder(ctx, poID, nil, nil, nil, nil, nil, nil, nil, nil, actor,
		POPaymentTerms{Method: strp("")})
	if err != nil || po.PaymentTerms != "Net 30" || po.PaymentMethod != "" {
		t.Fatalf("partial clear: %v %q / %q", err, po.PaymentTerms, po.PaymentMethod)
	}
	got, err := p.GetPurchaseOrder(ctx, poID)
	if err != nil || got.PaymentTerms != "Net 30" {
		t.Fatalf("get: %v %+v", err, got)
	}

	// Award copies the terms onto the PO it raises (tender rules from
	// migration 042: an approved requisition, quote lines, a justification).
	f := tenderSetup(t, p, ctx, 1)
	unsealed := false
	rfq, err := p.CreateRfq(ctx, RfqInput{Title: "Award terms " + uuid.NewString(), RequisitionID: f.reqID,
		Invited: f.vendors, Sealed: &unsealed, Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 1}}}, actor)
	if err != nil {
		t.Fatalf("rfq: %v", err)
	}
	q, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: rfq.Lines[0].ID, UnitPrice: 250}}}, actor)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	awarded, err := p.AwardRfq(ctx, rfq.ID, q.ID, "", "only bidder", "", nil, actor,
		POPaymentTerms{Terms: strp("50% advance"), Method: strp("Mobile money")})
	if err != nil {
		t.Fatalf("award: %v", err)
	}
	if awarded.PaymentTerms != "50% advance" || awarded.PaymentMethod != "Mobile money" {
		t.Fatalf("award returned %q / %q", awarded.PaymentTerms, awarded.PaymentMethod)
	}
	got, err = p.GetPurchaseOrder(ctx, awarded.ID)
	if err != nil || got.PaymentTerms != "50% advance" || got.PaymentMethod != "Mobile money" {
		t.Fatalf("awarded PO read back: %v %+v", err, got)
	}
	list, err := p.ListPurchaseOrders(ctx, 500, 0, awarded.ID)
	if err != nil || len(list) != 1 || list[0].PaymentMethod != "Mobile money" {
		t.Fatalf("list: %v %+v", err, list)
	}
}

// reportFixture inserts directly so dates, statuses and FX state are exact.
type reportFixture struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
}

func (f reportFixture) id(sql string, args ...any) string {
	f.t.Helper()
	var id string
	if err := f.pool.QueryRow(f.ctx, sql+` RETURNING id::text`, args...).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (f reportFixture) budget(code, period, periodEnd, account, dept string, allocated, pre, committed, spent float64) {
	var pe any
	if periodEnd != "" {
		pe = periodEnd
	}
	f.id(`INSERT INTO budgets (code, period, period_end, account_code, dept, allocated, pre_committed, committed, spent, remaining)
		VALUES ($1, $2, $3::date, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9::numeric, $6::numeric - $7::numeric - $8::numeric - $9::numeric)`,
		code, period, pe, account, dept, allocated, pre, committed, spent)
}

func (f reportFixture) req(status, created string) string {
	return f.id(`INSERT INTO requisitions (title, dept, status, created_at) VALUES ('RPT-req', 'Ops', $1, $2::date)`, status, created)
}

func (f reportFixture) po(vendor, status, pay, created, expected, currency string, total, stampedRate float64) string {
	var ex any
	if expected != "" {
		ex = expected
	}
	stamped := stampedRate > 0
	if !stamped {
		stampedRate = 1
	}
	return f.id(`INSERT INTO purchase_orders (vendor_id, title, status, payment_status, created_at, expected_date, currency, total,
			fx_rate_to_base, fx_rate_stamped_at)
		VALUES ($1, 'RPT-po', $2, $3, $4::date, $5::date, $6, $7, $8, CASE WHEN $9::bool THEN NOW() END)`,
		vendor, status, pay, created, ex, currency, total, stampedRate, stamped)
}

func cleanReportRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	for _, sql := range []string{
		`DELETE FROM grns WHERE po_id IN (SELECT id FROM purchase_orders WHERE title = 'RPT-po')`,
		`DELETE FROM invoices WHERE invoice_no LIKE 'RPT-%'`,
		`DELETE FROM rfqs WHERE title = 'RPT-rfq'`,
		`DELETE FROM purchase_orders WHERE title = 'RPT-po'`,
		`DELETE FROM requisitions WHERE title = 'RPT-req'`,
		`DELETE FROM budgets WHERE code LIKE 'RPT-%'`,
		`DELETE FROM contracts WHERE title = 'RPT-contract'`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestReportsSummaryAggregatesAndYearFilter(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	t.Setenv("PROCUREMENT_BASE_CURRENCY", "UGX")
	cleanReportRows(t, ctx, pool)
	t.Cleanup(func() { cleanReportRows(t, context.Background(), pool) })
	f := reportFixture{t: t, ctx: ctx, pool: pool}
	actor := "rpt-" + uuid.NewString()

	va, err := p.CreateVendor(ctx, "RPT A "+uuid.NewString(), "", "", "", "", "", "UG", "", 0, "Active", actor)
	if err != nil {
		t.Fatal(err)
	}
	vb, err := p.CreateVendor(ctx, "RPT B "+uuid.NewString(), "", "", "", "", "", "UG", "", 0, "Active", actor)
	if err != nil {
		t.Fatal(err)
	}

	// Budgets: two 2091 lines (one legacy FY, one finance account over two
	// months) and one 2092 envelope that must not count.
	f.budget("RPT-B1", "FY2091", "", "", "Ops", 1000, 100, 200, 300)
	f.budget("RPT-FIN:E:2091-03:5100:CC", "2091-03", "2091-03-31", "5100", "Ops", 500, 0, 50, 0)
	f.budget("RPT-FIN:E:2091-04:5100:CC", "2091-04", "2091-04-30", "5100", "Ops", 500, 0, 0, 100)
	f.budget("RPT-B2", "FY2092", "", "", "Lab", 7000, 0, 0, 0)

	// Requisitions (2091 unless noted). Mixed-case statuses fold together.
	r1 := f.req("approved", "2091-06-05")
	f.req("Approved", "2091-06-05")
	r3 := f.req("Pending Approval", "2091-06-05")
	f.req("Draft", "2091-06-05")
	f.req("Ordered", "2091-01-01")
	f.req("Pending Approval", "2092-02-01")
	f.id(`INSERT INTO rfqs (title, requisition_id, invited_vendor_ids) VALUES ('RPT-rfq', $1::uuid, ARRAY[$2, $3]::uuid[])`, r1, va.ID, vb.ID)
	f.id(`INSERT INTO rfqs (title, requisition_id, invited_vendor_ids) VALUES ('RPT-rfq', $1::uuid, ARRAY[$2]::uuid[])`, r3, va.ID)

	// Purchase orders.
	poA1 := f.po(va.ID, "Ordered", "Not Issued", "2091-03-01", "2091-06-01", "UGX", 1000, 0) // overdue
	poA2 := f.po(va.ID, "Approved", "Paid", "2091-03-02", "2091-07-01", "USD", 10, 3700)     // 37,000 base
	f.po(vb.ID, "Rejected", "Not Issued", "2091-03-03", "2091-01-01", "UGX", 999, 0)         // excluded
	f.po(vb.ID, "Closed", "Paid", "2091-03-04", "2091-05-01", "XTS", 5, 0)                   // no rate: counts, no value
	f.po(va.ID, "Ordered", "Not Issued", "2092-01-01", "2092-01-02", "UGX", 50, 0)           // 2092

	// Invoices: 2 of 4 are exceptions; one of vendor A's is on hold.
	for _, inv := range []struct{ vendor, match, status string }{
		{va.ID, "Matched", "Approved"},
		{va.ID, "Amount variance", "On Hold"},
		{vb.ID, "Matched", "Disputed"},
		{vb.ID, "Matched", "Approved"},
	} {
		f.id(`INSERT INTO invoices (invoice_no, vendor_id, amount, match_status, status, invoice_date)
			VALUES ('RPT-'||gen_random_uuid()::text, $1, 1, $2, $3, '2091-04-01')`, inv.vendor, inv.match, inv.status)
	}

	// Receipts against A's orders: on time, late, and a draft that is ignored.
	f.id(`INSERT INTO grns (po_id, vendor_id, status, received_date) VALUES ($1::uuid, $2, 'Posted', '2091-05-30')`, poA1, va.ID)
	f.id(`INSERT INTO grns (po_id, vendor_id, status, received_date) VALUES ($1::uuid, $2, 'Posted', '2091-07-05')`, poA2, va.ID)
	f.id(`INSERT INTO grns (po_id, vendor_id, status, received_date) VALUES ($1::uuid, $2, 'Draft', '2091-07-06')`, poA2, va.ID)

	// Contracts: one ends inside 60 days, one after, one inside but expired.
	for _, c := range []struct{ end, status string }{{"2091-07-01", "Active"}, {"2091-09-30", "Active"}, {"2091-06-20", "Expired"}} {
		f.id(`INSERT INTO contracts (vendor_id, title, end_date, status) VALUES ($1, 'RPT-contract', $2::date, $3)`, va.ID, c.end, c.status)
	}

	today := time.Date(2091, 6, 15, 0, 0, 0, 0, time.UTC)
	s, err := p.ReportsSummary(ctx, 2091, today)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if s.Year != 2091 || s.Currency != "UGX" {
		t.Fatalf("year/currency = %d / %q", s.Year, s.Currency)
	}
	if b := s.Budget; b.Allocated != 2000 || b.Committed != 350 || b.Spent != 400 || b.Remaining != 1250 {
		t.Fatalf("budget = %+v", b)
	}
	if len(s.BudgetsByDepartment) != 2 {
		t.Fatalf("budgetsByDepartment = %+v", s.BudgetsByDepartment)
	}
	fin := s.BudgetsByDepartment[0] // "5100" sorts before "RPT-B1"
	if fin.Department != "Ops" || fin.Code != "5100" || fin.Allocated != 1000 || fin.Committed != 50 || fin.Spent != 100 || fin.Remaining != 850 {
		t.Fatalf("finance line = %+v", fin)
	}

	byStatus := map[string]int{}
	for _, r := range s.RequisitionsByStatus {
		byStatus[r.Status] = r.Count
	}
	if len(byStatus) != 4 || byStatus["Approved"] != 2 || byStatus["Pending Approval"] != 1 || byStatus["Draft"] != 1 || byStatus["Ordered"] != 1 {
		t.Fatalf("requisitionsByStatus = %+v", s.RequisitionsByStatus)
	}

	byPay := map[string]ReportPaymentStatus{}
	for _, o := range s.OrdersByPaymentStatus {
		byPay[o.PaymentStatus] = o
	}
	if len(byPay) != 2 || byPay["Paid"].Count != 2 || !near(byPay["Paid"].Value, 37000) ||
		byPay["Not Issued"].Count != 1 || !near(byPay["Not Issued"].Value, 1000) {
		t.Fatalf("ordersByPaymentStatus = %+v", s.OrdersByPaymentStatus)
	}

	if len(s.Suppliers) != 2 {
		t.Fatalf("suppliers = %+v", s.Suppliers)
	}
	a, b := s.Suppliers[0], s.Suppliers[1]
	if a.VendorID != va.ID || a.Name != va.Name || a.Orders != 2 || !near(a.OrderedValue, 38000) || a.OverdueOrders != 1 ||
		a.InvoicesOnHold != 1 || a.OnTimeReceipts != 1 || a.LateReceipts != 1 {
		t.Fatalf("supplier A = %+v", a)
	}
	if b.VendorID != vb.ID || b.Orders != 1 || b.OrderedValue != 0 || b.OverdueOrders != 0 || b.InvoicesOnHold != 0 {
		t.Fatalf("supplier B = %+v", b)
	}

	k := s.KPIs
	// Forward requisitions: approved×2, pending, ordered = 4; one has a 2-vendor RFQ.
	if !near(k.CompetitiveRate, 0.25) || !near(k.InvoiceExceptionRate, 0.5) || k.OverdueOrders != 1 ||
		!near(k.AvgOpenRequisitionAgeDays, 10) || k.ContractsEndingIn60Days != 1 ||
		k.PlannedRequisitions != 0 || k.UnplannedRequisitions != 4 {
		t.Fatalf("kpis = %+v", k)
	}

	// Year filter: 2092 sees only its own rows.
	s2, err := p.ReportsSummary(ctx, 2092, today)
	if err != nil {
		t.Fatalf("summary 2092: %v", err)
	}
	if s2.Budget.Allocated != 7000 || len(s2.BudgetsByDepartment) != 1 || s2.BudgetsByDepartment[0].Department != "Lab" {
		t.Fatalf("2092 budgets = %+v / %+v", s2.Budget, s2.BudgetsByDepartment)
	}
	if len(s2.RequisitionsByStatus) != 1 || s2.RequisitionsByStatus[0].Count != 1 {
		t.Fatalf("2092 requisitions = %+v", s2.RequisitionsByStatus)
	}
	if len(s2.Suppliers) != 1 || s2.Suppliers[0].Orders != 1 || s2.KPIs.OverdueOrders != 0 || s2.KPIs.InvoiceExceptionRate != 0 {
		t.Fatalf("2092 orders = %+v / %+v", s2.Suppliers, s2.KPIs)
	}

	// An empty year is all zeros and empty (not null) lists.
	s3, err := p.ReportsSummary(ctx, 2093, today)
	if err != nil {
		t.Fatalf("summary 2093: %v", err)
	}
	if s3.Budget != (ReportBudgetTotals{}) || s3.RequisitionsByStatus == nil || len(s3.Suppliers) != 0 || s3.KPIs.CompetitiveRate != 0 {
		t.Fatalf("empty year = %+v", s3)
	}
}
