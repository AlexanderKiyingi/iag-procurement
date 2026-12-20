package repo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Tenders: split awards, the minimum number of quotes, orders above the
// requisition, scoring and closing-date changes (plan 3.3, migration 062).
// Requires TEST_DATABASE_URL.

func tenderControls() Controls {
	c := DefaultControls()
	c.EnforceMinQuotes, c.EnforceRequisitionOverage = true, true
	return c
}

func preCommitted(t *testing.T, p *Procurement, ctx context.Context, budgetID string) (pre, committed float64) {
	t.Helper()
	if err := p.pool.QueryRow(ctx, `SELECT pre_committed::float8, committed::float8 FROM budgets WHERE id = $1`, budgetID).Scan(&pre, &committed); err != nil {
		t.Fatal(err)
	}
	return
}

// twoLineRfq makes an unsealed RFQ with two lines (10 chairs, 2 desks) invited
// to two suppliers, A quoting 40/100 and B quoting 30/120.
func twoLineRfq(t *testing.T, p *Procurement, ctx context.Context, f tenderFixture) (r *models.Rfq, qa, qb *models.RfqQuote) {
	t.Helper()
	unsealed := false
	due := time.Now().UTC().AddDate(0, 0, 10)
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Furniture", RequisitionID: f.reqID, Invited: f.vendors[:2], Sealed: &unsealed, DueDate: &due,
		Lines: []RfqLineInput{{ItemID: f.items[0], Description: "Chair", Qty: 10}, {ItemID: f.items[1], Description: "Desk", Qty: 2}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	quote := func(vendor string, p1, p2 float64) *models.RfqQuote {
		q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: vendor, Currency: "UGX", Lines: []QuoteLineInput{
			{RfqLineID: r.Lines[0].ID, UnitPrice: p1}, {RfqLineID: r.Lines[1].ID, UnitPrice: p2}}}, "buyer")
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	return r, quote(f.vendors[0], 40, 100), quote(f.vendors[1], 30, 120)
}

func TestSplitAwardRaisesOneOrderPerSupplierAndReleasesTheReserveOnce(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(tenderControls())
	f := tenderSetup(t, p, ctx, 2)
	// A second approved requisition on the same budget, so a second release of
	// the first one's reserve could not hide behind a floor of zero.
	req2, err := p.CreateRequisition(WithChargeOtherDept(ctx), "Other", "ANY", "req@x", "", "", nil, 2000, "UGX", f.budgetID, "", "req@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req2.ID, "boss-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	pre0, com0 := preCommitted(t, p, ctx, f.budgetID)
	r, qa, qb := twoLineRfq(t, p, ctx, f)

	res, err := p.AwardRfqSplit(ctx, r.ID, SplitAwardInput{Justification: "best price per line", Assignments: []SplitAssignment{
		{RfqLineID: r.Lines[0].ID, QuoteID: qb.ID}, {RfqLineID: r.Lines[1].ID, VendorID: f.vendors[0]}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Orders) != 2 {
		t.Fatalf("%d orders, want 2", len(res.Orders))
	}
	byVendor := map[string]*models.Po{}
	for _, po := range res.Orders {
		byVendor[po.VendorID] = po
		if po.RequisitionID != f.reqID || po.BudgetID != f.budgetID || po.DocNo == "" || po.Status != "Approved" {
			t.Fatalf("order = %+v", po)
		}
	}
	b, a := byVendor[f.vendors[1]], byVendor[f.vendors[0]]
	if b == nil || a == nil || b.Total != 300 || len(b.Items) != 1 || b.Items[0].ItemID != f.items[0] || b.Items[0].Qty != 10 || b.Items[0].Price != 30 ||
		a.Total != 200 || len(a.Items) != 1 || a.Items[0].ItemID != f.items[1] || a.Items[0].Price != 100 {
		t.Fatalf("orders: A=%+v B=%+v", a, b)
	}
	got, _ := p.GetRfq(ctx, r.ID)
	if got.Status != "Awarded" || got.AwardJustification != "best price per line" {
		t.Fatalf("rfq = %+v", got)
	}
	var kind string
	var awards int
	if err := p.pool.QueryRow(ctx, `SELECT award_kind, (SELECT COUNT(*) FROM rfq_awards WHERE rfq_id = rfqs.id) FROM rfqs WHERE id = $1`, r.ID).Scan(&kind, &awards); err != nil || kind != "split" || awards != 2 {
		t.Fatalf("award record: %q %d %v", kind, awards, err)
	}
	// The first requisition's 1,000 was released once; the second's 2,000 is
	// untouched; 500 is committed.
	pre, com := preCommitted(t, p, ctx, f.budgetID)
	if pre != pre0-1000 || com != com0+500 {
		t.Fatalf("pre-committed %v→%v, committed %v→%v; want %v and %v", pre0, pre, com0, com, pre0-1000, com0+500)
	}
	// Cancelling every order brings the commitments back to where they began.
	cancelled := "Cancelled"
	for _, po := range res.Orders {
		if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "t"); err != nil {
			t.Fatal(err)
		}
	}
	if _, com := preCommitted(t, p, ctx, f.budgetID); com != com0 {
		t.Fatalf("committed after cancelling every order = %v, want %v", com, com0)
	}
	_ = qa
}

func TestSplitAwardRefusalsLeaveNothingBehind(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(tenderControls())
	f := tenderSetup(t, p, ctx, 2)
	r, qa, qb := twoLineRfq(t, p, ctx, f)
	line := func(i int, q *models.RfqQuote) SplitAssignment {
		return SplitAssignment{RfqLineID: r.Lines[i].ID, QuoteID: q.ID}
	}
	for name, c := range map[string]struct {
		in   []SplitAssignment
		kind error
	}{
		"a line with offers and no winner": {[]SplitAssignment{line(0, qa)}, ErrInvalidArgument},
		"two winners for one line":         {[]SplitAssignment{line(0, qa), line(0, qb), line(1, qa)}, ErrInvalidArgument},
		"no winners":                       {nil, ErrInvalidArgument},
		"a quote that is not here":         {[]SplitAssignment{line(0, qa), {RfqLineID: r.Lines[1].ID, QuoteID: uuid.NewString()}}, ErrNotFound},
	} {
		if _, err := p.AwardRfqSplit(ctx, r.ID, SplitAwardInput{Justification: "why", Assignments: c.in}, "buyer"); !errors.Is(err, c.kind) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if _, err := p.AwardRfqSplit(ctx, r.ID, SplitAwardInput{Assignments: []SplitAssignment{line(0, qa), line(1, qb)}}, "buyer"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no justification: %v", err)
	}
	// The second supplier is suspended after the first order was raised in the
	// same transaction: neither order, nor the award, survives.
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET quality_status = 'suspended' WHERE id = $1`, f.vendors[1]); err != nil {
		t.Fatal(err)
	}
	pre0, com0 := preCommitted(t, p, ctx, f.budgetID)
	if _, err := p.AwardRfqSplit(ctx, r.ID, SplitAwardInput{Justification: "why", Assignments: []SplitAssignment{line(0, qb), line(1, qa)}}, "buyer"); !errors.Is(err, ErrSupplierSuspended) {
		t.Fatalf("suspended supplier: %v", err)
	}
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM purchase_orders WHERE requisition_id = $1`, f.reqID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d orders after a refused award, %v", n, err)
	}
	if pre, com := preCommitted(t, p, ctx, f.budgetID); pre != pre0 || com != com0 {
		t.Fatalf("budget moved by a refused award: %v/%v → %v/%v", pre0, com0, pre, com)
	}
	if got, _ := p.GetRfq(ctx, r.ID); got.Status == "Awarded" {
		t.Fatal("a refused award marked the RFQ awarded")
	}
	// A supplier that did not price a line cannot win it.
	one, err := p.CreateRfq(ctx, RfqInput{Title: "Two", RequisitionID: f.reqID, Invited: f.vendors[:1], Sealed: new(bool),
		Lines: []RfqLineInput{{ItemID: f.items[0], Description: "Chair", Qty: 1}, {ItemID: f.items[1], Description: "Desk", Qty: 1}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateRfqQuote(ctx, one.ID, QuoteInput{VendorID: f.vendors[0], Lines: []QuoteLineInput{{RfqLineID: one.Lines[0].ID, UnitPrice: 5}, {RfqLineID: one.Lines[1].ID, NoBid: true}}}, "buyer"); err != nil {
		t.Fatal(err)
	}
	q1, _ := p.ListRfqQuotes(ctx, one.ID)
	if _, err := p.AwardRfqSplit(ctx, one.ID, SplitAwardInput{Justification: "why", Assignments: []SplitAssignment{
		{RfqLineID: one.Lines[0].ID, QuoteID: q1[0].ID}, {RfqLineID: one.Lines[1].ID, QuoteID: q1[0].ID}}}, "buyer"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("an unpriced line: %v", err)
	}
	// Sealed tenders cannot be awarded before they open.
	sealed, err := p.CreateRfq(ctx, RfqInput{Title: "Sealed", RequisitionID: f.reqID, Invited: f.vendors[:1],
		Lines: []RfqLineInput{{ItemID: f.items[0], Description: "Chair", Qty: 1}}, DueDate: func() *time.Time { d := time.Now().UTC().AddDate(0, 0, 5); return &d }()}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.AwardRfqSplit(ctx, sealed.ID, SplitAwardInput{Justification: "why", Assignments: []SplitAssignment{{RfqLineID: sealed.Lines[0].ID, VendorID: f.vendors[0]}}}, "buyer"); !errors.Is(err, ErrConflict) {
		t.Fatalf("sealed: %v", err)
	}
}

// bigRfq is an RFQ for one line worth 6,000 (1 × 6,000), above the test threshold of 5,000, invited to
// all vendors; quotes are added by quoteFrom.
func bigRfq(t *testing.T, p *Procurement, ctx context.Context, f tenderFixture) *models.Rfq {
	t.Helper()
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Generator", RequisitionID: f.reqID, Invited: f.vendors, Sealed: new(bool),
		Lines: []RfqLineInput{{ItemID: f.items[0], Description: "Generator", Qty: 1}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func quoteFrom(t *testing.T, p *Procurement, ctx context.Context, r *models.Rfq, vendor string, price float64) *models.RfqQuote {
	t.Helper()
	q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: vendor, Currency: "UGX", Lines: []QuoteLineInput{{RfqLineID: r.Lines[0].ID, UnitPrice: price}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestMinimumQuotes(t *testing.T) {
	p, ctx := testProcurement(t)
	c := tenderControls()
	c.EnforceRequisitionOverage = false // the awards below are far above the requisition
	c.MinQuotesFrom = 5000              // so the budget of 10M lasts
	p.SetControls(c)
	f := tenderSetup(t, p, ctx, 3)

	// One quote of 6,000,000: refused without a reason that says why.
	r := bigRfq(t, p, ctx, f)
	q1 := quoteFrom(t, p, ctx, r, f.vendors[0], 6000)
	_, err := p.AwardRfq(ctx, r.ID, q1.ID, "", "cheapest", "", nil, "buyer")
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Only 1 of the 3 quotes") {
		t.Fatalf("one quote, short reason: %v", err)
	}
	// The evaluation lists who did not quote; they do not count.
	ev, err := p.EvaluateRfq(ctx, r.ID)
	if err != nil || ev.Quorum.Counted != 1 || ev.Quorum.MinQuotes != 3 || len(ev.Quorum.NotQuoted) != 2 || !ev.Quorum.Enforced {
		t.Fatalf("quorum = %+v, %v", ev.Quorum, err)
	}
	// A written reason lets it through, and the audit trail keeps it.
	po, err := p.AwardRfq(ctx, r.ID, q1.ID, "", "only one supplier stocks this model", "", nil, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(po.Warnings, " "), "Only 1 of the 3") {
		t.Fatalf("warnings = %v", po.Warnings)
	}
	var d string
	if err := p.pool.QueryRow(ctx, `SELECT detail FROM audit_entries WHERE target = $1 AND action = 'award.few_quotes'`, r.ID).Scan(&d); err != nil || !strings.Contains(d, "only one supplier stocks") {
		t.Fatalf("audit = %q, %v", d, err)
	}
	var counted, required int
	if err := p.pool.QueryRow(ctx, `SELECT quotes_counted, min_quotes FROM rfqs WHERE id = $1`, r.ID).Scan(&counted, &required); err != nil || counted != 1 || required != 3 {
		t.Fatalf("recorded %d of %d, %v", counted, required, err)
	}

	// Three quotes: no reason needed beyond the usual justification.
	r2 := bigRfq(t, p, ctx, f)
	quoteFrom(t, p, ctx, r2, f.vendors[1], 6100)
	quoteFrom(t, p, ctx, r2, f.vendors[2], 6200)
	q := quoteFrom(t, p, ctx, r2, f.vendors[0], 6000)
	if po, err := p.AwardRfq(ctx, r2.ID, q.ID, "", "cheapest", "", nil, "buyer"); err != nil || strings.Contains(strings.Join(po.Warnings, " "), "Only") {
		t.Fatalf("three quotes: %+v %v", po, err)
	}

	// Under the threshold one quote is enough.
	r3 := bigRfq(t, p, ctx, f)
	q3 := quoteFrom(t, p, ctx, r3, f.vendors[0], 4999)
	if _, err := p.AwardRfq(ctx, r3.ID, q3.ID, "", "cheapest", "", nil, "buyer"); err != nil {
		t.Fatalf("below the threshold: %v", err)
	}

	// A split award counts the whole award, and the quotes of the whole RFQ.
	r4 := bigRfq(t, p, ctx, f)
	q4 := quoteFrom(t, p, ctx, r4, f.vendors[0], 6000)
	_, err = p.AwardRfqSplit(ctx, r4.ID, SplitAwardInput{Justification: "x", Assignments: []SplitAssignment{{RfqLineID: r4.Lines[0].ID, QuoteID: q4.ID}}}, "buyer")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("split on one quote: %v", err)
	}

	// With the rule off the award goes ahead and says so.
	c.EnforceMinQuotes = false
	p.SetControls(c)
	r5 := bigRfq(t, p, ctx, f)
	q5 := quoteFrom(t, p, ctx, r5, f.vendors[0], 6000)
	if po, err := p.AwardRfq(ctx, r5.ID, q5.ID, "", "cheapest", "", nil, "buyer"); err != nil || !strings.Contains(strings.Join(po.Warnings, " "), "Only 1 of the 3") {
		t.Fatalf("rule off: %+v %v", po, err)
	}
}

func TestOrdersAboveTheRequisition(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(tenderControls())
	f := tenderSetup(t, p, ctx, 1) // the requisition is approved for 1,000
	order := func(price float64) (*models.Po, error) {
		return p.CreatePurchaseOrder(ctx, f.vendors[0], "Chairs", "UGX", f.budgetID, f.reqID, nil,
			[]models.PoLine{{ItemID: f.items[0], Qty: 1, Price: price}}, "buyer")
	}
	a, err := order(600)
	if err != nil {
		t.Fatal(err)
	}
	// 600 + 500 is exactly 10% over: allowed. One more unit is not.
	b, err := order(500)
	if err != nil {
		t.Fatalf("exactly 10%% over: %v", err)
	}
	_, err = order(1)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "10% allowed over") {
		t.Fatalf("over the ceiling: %v", err)
	}
	// Existing orders keep working: their title can change, and they can come down.
	title := "Renamed"
	if _, err := p.UpdatePurchaseOrder(ctx, b.ID, nil, &title, nil, nil, nil, nil, nil, nil, "t"); err != nil {
		t.Fatalf("title: %v", err)
	}
	up := []models.PoLine{{ItemID: f.items[0], Qty: 1, Price: 501}}
	if _, err := p.UpdatePurchaseOrder(ctx, b.ID, nil, nil, nil, nil, nil, nil, &up, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("growing past the ceiling: %v", err)
	}
	down := []models.PoLine{{ItemID: f.items[0], Qty: 1, Price: 400}}
	if _, err := p.UpdatePurchaseOrder(ctx, b.ID, nil, nil, nil, nil, nil, nil, &down, nil, "t"); err != nil {
		t.Fatalf("coming down: %v", err)
	}
	// A cancelled order gives its value back.
	cancelled := "Cancelled"
	if _, err := p.UpdatePurchaseOrder(ctx, a.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := order(700); err != nil {
		t.Fatalf("after cancelling: %v", err)
	}

	// In base currency: 600 X at a rate of 2 is UGX 1,200, over 1,100 on its own.
	g := tenderSetup(t, p, ctx, 1)
	cur := "X" + strings.ToUpper(uuid.NewString()[:5])
	if err := p.UpsertFXRate(ctx, cur, "", 2, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreatePurchaseOrder(ctx, g.vendors[0], "Chairs", cur, g.budgetID, g.reqID, nil,
		[]models.PoLine{{ItemID: g.items[0], Qty: 1, Price: 600}}, "buyer"); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign currency: %v", err)
	}
	if _, err := p.CreatePurchaseOrder(ctx, g.vendors[0], "Chairs", cur, g.budgetID, g.reqID, nil,
		[]models.PoLine{{ItemID: g.items[0], Qty: 1, Price: 500}}, "buyer"); err != nil {
		t.Fatalf("foreign currency within the ceiling: %v", err)
	}

	// With the rule off the order goes ahead and warns.
	p.SetControls(DefaultControls())
	h := tenderSetup(t, p, ctx, 1)
	po, err := p.CreatePurchaseOrder(ctx, h.vendors[0], "Chairs", "UGX", h.budgetID, h.reqID, nil,
		[]models.PoLine{{ItemID: h.items[0], Qty: 1, Price: 5000}}, "buyer")
	if err != nil || len(po.Warnings) != 1 {
		t.Fatalf("rule off: %+v %v", po, err)
	}
}

func TestOrdersAboveTheRequisitionAreHeldUnderLock(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(tenderControls())
	f := tenderSetup(t, p, ctx, 1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, refused := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.CreatePurchaseOrder(ctx, f.vendors[0], "Chairs", "UGX", f.budgetID, f.reqID, nil,
				[]models.PoLine{{ItemID: f.items[0], Qty: 1, Price: 300}}, "buyer")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrConflict):
				refused++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 3 || refused != 5 {
		t.Fatalf("%d orders, %d refused; want 3 and 5 (ceiling 1,100)", ok, refused)
	}
}

func TestSplitAwardIsHeldToTheRequisitionAsAWhole(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(tenderControls())
	f := tenderSetup(t, p, ctx, 2) // approved for 1,000: the ceiling is 1,100
	r, qa, qb := twoLineRfq(t, p, ctx, f)
	// 300 + 200 = 500: neither part is near the ceiling, and the sum is under it.
	if _, err := p.AwardRfqSplit(ctx, r.ID, SplitAwardInput{Justification: "split", Assignments: []SplitAssignment{
		{RfqLineID: r.Lines[0].ID, QuoteID: qb.ID}, {RfqLineID: r.Lines[1].ID, QuoteID: qa.ID}}}, "buyer"); err != nil {
		t.Fatalf("a split inside the ceiling: %v", err)
	}
	// A split whose parts are each under 1,100 but add up to more is refused.
	g := tenderSetup(t, p, ctx, 2)
	unsealed := false
	r2, err := p.CreateRfq(ctx, RfqInput{Title: "Big", RequisitionID: g.reqID, Invited: g.vendors, Sealed: &unsealed,
		Lines: []RfqLineInput{{ItemID: g.items[0], Description: "Chair", Qty: 1}, {ItemID: g.items[1], Description: "Desk", Qty: 1}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	q := func(v string) *models.RfqQuote {
		x, err := p.CreateRfqQuote(ctx, r2.ID, QuoteInput{VendorID: v, Currency: "UGX", Lines: []QuoteLineInput{
			{RfqLineID: r2.Lines[0].ID, UnitPrice: 700}, {RfqLineID: r2.Lines[1].ID, UnitPrice: 700}}}, "buyer")
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	x, y := q(g.vendors[0]), q(g.vendors[1])
	pre0, com0 := preCommitted(t, p, ctx, g.budgetID)
	_, err = p.AwardRfqSplit(ctx, r2.ID, SplitAwardInput{Justification: "split", Assignments: []SplitAssignment{
		{RfqLineID: r2.Lines[0].ID, QuoteID: x.ID}, {RfqLineID: r2.Lines[1].ID, QuoteID: y.ID}}}, "buyer")
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "10% allowed over") {
		t.Fatalf("a split over the ceiling: %v", err)
	}
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM purchase_orders WHERE requisition_id = $1`, g.reqID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d orders after a refused split, %v", n, err)
	}
	if pre, com := preCommitted(t, p, ctx, g.budgetID); pre != pre0 || com != com0 {
		t.Fatalf("budget moved by a refused split: %v/%v → %v/%v", pre0, com0, pre, com)
	}
}

func TestScoringIsSetBeforeClosingAndHidesPricesUntilOpen(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(DefaultControls())
	f := tenderSetup(t, p, ctx, 2)
	due := time.Now().UTC().AddDate(0, 0, 5)
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Scored", RequisitionID: f.reqID, Invited: f.vendors, DueDate: &due, // sealed by default
		Lines: []RfqLineInput{{ItemID: f.items[0], Description: "Chair", Qty: 1}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetRfqScoring(ctx, r.ID, &ScoreWeights{Price: 50, Delivery: 10, Quality: 10, Technical: 20}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("weights adding to 90: %v", err)
	}
	if _, err := p.SetRfqScores(ctx, r.ID, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("scores before weights: %v", err)
	}
	if _, err := p.SetRfqScoring(ctx, r.ID, &ScoreWeights{Price: 50, Delivery: 10, Quality: 20, Technical: 20}, "t"); err != nil {
		t.Fatal(err)
	}
	qa := quoteFrom(t, p, ctx, r, f.vendors[0], 100)
	qb := quoteFrom(t, p, ctx, r, f.vendors[1], 200)
	d := func(v float64) *float64 { return &v }
	sc, err := p.SetRfqScores(ctx, r.ID, []ScoreInput{
		{QuoteID: qa.ID, Delivery: d(80), Quality: d(70), Technical: d(60)},
		{QuoteID: qb.ID, Delivery: d(90), Quality: d(90), Technical: d(100)}}, "t")
	if err != nil {
		t.Fatal(err)
	}
	// Sealed: the people's scores are there, but nothing derived from a price.
	if sc.Open || sc.Locked {
		t.Fatalf("sealed state = open %v locked %v", sc.Open, sc.Locked)
	}
	for _, q := range sc.Quotes {
		if q.Price != nil || q.Total != nil || q.Rank != nil || q.Delivery == nil {
			t.Fatalf("a sealed score view leaked or lost something: %+v", q)
		}
	}
	if _, err := p.SetRfqScores(ctx, r.ID, []ScoreInput{{QuoteID: qa.ID, Technical: d(101)}}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("score above 100: %v", err)
	}
	// The closing date passes: the weights lock, the quotes open, prices score.
	if _, err := p.pool.Exec(ctx, `UPDATE rfqs SET due_date = CURRENT_DATE - 1 WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetRfqScoring(ctx, r.ID, &ScoreWeights{Price: 10, Delivery: 30, Quality: 30, Technical: 30}, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("weights after closing: %v", err)
	}
	if _, err := p.SetRfqScoring(ctx, r.ID, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("clearing after closing: %v", err)
	}
	sc, err = p.GetRfqScoring(ctx, r.ID)
	if err != nil || !sc.Open || !sc.Locked {
		t.Fatalf("after closing: %+v %v", sc, err)
	}
	totals := map[string]float64{}
	for _, q := range sc.Quotes {
		if q.Price == nil || q.Total == nil || q.Rank == nil {
			t.Fatalf("an open score view lacks a figure: %+v", q)
		}
		totals[q.QuoteID] = *q.Total
	}
	// A: price 100 (lowest), B: price 50.  A = 0.5*100+0.1*80+0.2*70+0.2*60 = 84; B = 25+9+18+20 = 72.
	if totals[qa.ID] != 84 || totals[qb.ID] != 72 {
		t.Fatalf("totals = %v, want A 84 and B 72", totals)
	}
	// The winner need not be the top score: the award goes through, and the
	// audit trail notes it.
	if _, err := p.AwardRfq(ctx, r.ID, qb.ID, "", "better references", "", nil, "buyer"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_entries WHERE target = $1 AND action = 'award.not_top_scored'`, r.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("not-top-scored notes = %d, %v", n, err)
	}
	// And the sealed audit trail carries no score or price.
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_entries WHERE target = $1 AND action IN ('rfq.scores', 'rfq.scoring') AND detail ~ '[0-9]{3}'`, r.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("score audit rows with figures = %d, %v", n, err)
	}
}

func TestChangingTheClosingDate(t *testing.T) {
	p, ctx := testProcurement(t)
	f := tenderSetup(t, p, ctx, 2)
	due := time.Now().UTC().AddDate(0, 0, 5)
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Dated", RequisitionID: f.reqID, Invited: f.vendors, DueDate: &due,
		Lines: []RfqLineInput{{ItemID: f.items[0], Description: "Chair", Qty: 1}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	notices := func() (n int) {
		if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM notifications WHERE event_type = 'rfq.due_changed' AND title LIKE '%' || (SELECT doc_no FROM rfqs WHERE id = $1) || '%'`, r.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	patch := func(d time.Time) (*models.Rfq, error) {
		dp := &d
		return p.UpdateRfq(ctx, r.ID, nil, nil, &dp, nil, nil, nil, nil, nil, "buyer")
	}
	// Re-sending the same date is not a change.
	if _, err := patch(due); err != nil || notices() != 0 {
		t.Fatalf("same date: %v, %d notices", err, notices())
	}
	later := due.AddDate(0, 0, 7)
	got, err := patch(later)
	if err != nil || got.DueDate != later.Format("2006-01-02") {
		t.Fatalf("later: %+v %v", got, err)
	}
	if notices() != 1 {
		t.Fatalf("%d notices, want 1", notices())
	}
	var body string
	var invited int
	if err := p.pool.QueryRow(ctx, `SELECT body FROM notifications WHERE event_type = 'rfq.due_changed' ORDER BY id DESC LIMIT 1`).Scan(&body); err != nil || !strings.Contains(body, "moved from") {
		t.Fatalf("notice = %q, %v", body, err)
	}
	if err := p.pool.QueryRow(ctx, `SELECT invited_count FROM rfq_due_changes WHERE rfq_id = $1`, r.ID).Scan(&invited); err != nil || invited != 2 {
		t.Fatalf("invited count = %d, %v", invited, err)
	}
	if _, err := patch(time.Now().UTC().AddDate(0, 0, -3)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("a date in the past: %v", err)
	}
	// Once the date has passed the quotes are open and it cannot move.
	if _, err := p.pool.Exec(ctx, `UPDATE rfqs SET due_date = CURRENT_DATE - 1 WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := patch(later); !errors.Is(err, ErrConflict) {
		t.Fatalf("after closing: %v", err)
	}
	// Nor can one under evaluation.
	if _, err := p.pool.Exec(ctx, `UPDATE rfqs SET due_date = CURRENT_DATE + 3, status = 'Evaluation' WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := patch(later); !errors.Is(err, ErrConflict) {
		t.Fatalf("under evaluation: %v", err)
	}
	if notices() != 1 {
		t.Fatalf("a refused change raised a notice: %d", notices())
	}
}

// A service asked for on a requisition is tendered and ordered as a service;
// a goods line nobody linked to the catalogue is still refused.
func TestServiceIsTenderedAndOrdered(t *testing.T) {
	p, ctx := testProcurement(t)
	f := tenderSetup(t, p, ctx, 2)
	lines := []RequisitionLineInput{{Description: "Roof repair", Qty: 1, UOM: "job", EstUnitPrice: 400, Service: true}, {ItemID: f.items[0], Qty: 2, EstUnitPrice: 50}}
	req, err := p.CreateRequisition(WithChargeOtherDept(ctx), "Roof", "ANY", "req@x", "", "", nil, 500, "UGX", f.budgetID, "", "req@x", RequisitionAssignment{Lines: &lines})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Lines) != 2 || !req.Lines[0].Service || req.Lines[1].Service {
		t.Fatalf("lines = %+v", req.Lines)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "boss-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	unsealed := false
	for _, split := range []bool{false, true} {
		r, err := p.CreateRfq(ctx, RfqInput{Title: "Roof", RequisitionID: req.ID, Invited: f.vendors[:2], Sealed: &unsealed}, "buyer")
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Lines) != 2 || !r.Lines[0].Service {
			t.Fatalf("rfq lines = %+v", r.Lines)
		}
		q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX", Lines: []QuoteLineInput{
			{RfqLineID: r.Lines[0].ID, UnitPrice: 390}, {RfqLineID: r.Lines[1].ID, UnitPrice: 45}}}, "buyer")
		if err != nil {
			t.Fatal(err)
		}
		var po *models.Po
		if split {
			res, err := p.AwardRfqSplit(ctx, r.ID, SplitAwardInput{Justification: "only complete offer", Assignments: []SplitAssignment{
				{RfqLineID: r.Lines[0].ID, QuoteID: q.ID}, {RfqLineID: r.Lines[1].ID, QuoteID: q.ID}}}, "buyer")
			if err != nil {
				t.Fatal(err)
			}
			po = res.Orders[0]
		} else if po, err = p.AwardRfq(ctx, r.ID, q.ID, "", "only complete offer", "", nil, "buyer"); err != nil {
			t.Fatal(err)
		}
		if len(po.Items) != 2 || po.Items[0].Description != "Roof repair" || po.Items[0].ItemID != "" || po.Items[0].UOM != "job" || po.Items[1].ItemID != f.items[0] {
			t.Fatalf("split=%v: order lines = %+v", split, po.Items)
		}
		cancelled := "Cancelled"
		if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "t"); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET status = 'Approved' WHERE id = $1`, req.ID); err != nil {
			t.Fatal(err)
		}
	}

	r, err := p.CreateRfq(ctx, RfqInput{Title: "Unlinked", Invited: f.vendors[:2], Sealed: &unsealed, Lines: []RfqLineInput{{Description: "Ladder", Qty: 1}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX", Lines: []QuoteLineInput{{RfqLineID: r.Lines[0].ID, UnitPrice: 9}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.AwardRfq(ctx, r.ID, q.ID, "", "only offer we had", "", nil, "buyer"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unlinked goods: %v", err)
	}
}
