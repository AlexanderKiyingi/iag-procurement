package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Phase 4 of the procurement gap plan: full tender (D6). Requires
// TEST_DATABASE_URL.

type tenderFixture struct {
	reqID, budgetID string
	vendors         []string
	items           []string
}

// tenderSetup creates an approved requisition, n active vendors and two items.
func tenderSetup(t *testing.T, p *Procurement, ctx context.Context, n int) tenderFixture {
	t.Helper()
	p.SetApprovalThreshold(1_000_000_000)
	var f tenderFixture
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	f.budgetID = b.ID
	req, err := p.CreateRequisition(ctx, "Office chairs", dept, "req@x", "", "", nil, 1000, "UGX", b.ID, "", "req@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "boss-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	f.reqID = req.ID
	for i := 0; i < n; i++ {
		v, err := p.CreateVendor(ctx, "V "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "NET30", 0, "Active", "t")
		if err != nil {
			t.Fatal(err)
		}
		f.vendors = append(f.vendors, v.ID)
	}
	for i := 0; i < 2; i++ {
		it, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Chair", "Furniture", "pc", 0, 0, 0, "UGX", "", nil, "t")
		if err != nil {
			t.Fatal(err)
		}
		f.items = append(f.items, it.ID)
	}
	return f
}

func TestRfqCreateNeedsApprovedRequisitionAndActiveInvitees(t *testing.T) {
	p, ctx := testProcurement(t)
	f := tenderSetup(t, p, ctx, 3)
	if _, err := p.CreateRfq(ctx, RfqInput{Title: "No req"}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no requisition: %v", err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET status = 'Inactive' WHERE id = $1`, f.vendors[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET quality_status = 'suspended' WHERE id = $1`, f.vendors[2]); err != nil {
		t.Fatal(err)
	}
	for _, bad := range f.vendors[1:] {
		if _, err := p.CreateRfq(ctx, RfqInput{Title: "R", RequisitionID: f.reqID, Invited: []string{bad}}, "t"); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("invite %s: %v", bad, err)
		}
	}
	// Defaults: sealed, and one line describing the requisition.
	r, err := p.CreateRfq(ctx, RfqInput{Title: "R", RequisitionID: f.reqID, Invited: []string{f.vendors[0]}}, "t")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Sealed || len(r.Lines) != 1 || r.Lines[0].Description != "Office chairs" || r.Lines[0].Qty != 1 ||
		len(r.InvitedVendorIDs) != 1 || r.DocNo == "" {
		t.Fatalf("created = %+v", r)
	}
	// PATCH cannot invite a suspended vendor either.
	bad := []string{f.vendors[2]}
	if _, err := p.UpdateRfq(ctx, r.ID, nil, nil, nil, nil, &bad, nil, nil, nil, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("patch invite suspended: %v", err)
	}
}

func TestSealedTenderPortalEvaluationAndAward(t *testing.T) {
	p, ctx := testProcurement(t)
	f := tenderSetup(t, p, ctx, 3)
	a, b, outsider := f.vendors[0], f.vendors[1], f.vendors[2]
	tomorrow := time.Now().UTC().Add(24 * time.Hour)
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Chairs", RequisitionID: f.reqID, Invited: []string{a, b}, DueDate: &tomorrow,
		Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 10}, {ItemID: f.items[1], Qty: 2, Description: "Desks", UOM: "pc"}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	l1, l2 := r.Lines[0].ID, r.Lines[1].ID
	if r.SealedUntil == nil || r.Lines[0].Description != "Chair" || r.Lines[0].UOM != "pc" {
		t.Fatalf("rfq = %+v", r)
	}
	lead := 5
	// Vendor A's quote, entered by a buyer.
	qa, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: a, Currency: "UGX", Lines: []QuoteLineInput{
		{RfqLineID: l1, UnitPrice: 100, Qty: 10, LeadTimeDays: &lead}, {RfqLineID: l2, UnitPrice: 500}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if qa.Amount != nil || qa.SealedUntil == nil || qa.SubmittedBy != "buyer" || qa.Lines[0].UnitPrice != nil {
		t.Fatalf("buyer view while sealed = %+v", qa)
	}
	// An uninvited vendor cannot be quoted for, or quote through the portal.
	if _, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: outsider, Lines: []QuoteLineInput{{RfqLineID: l1, UnitPrice: 1}}}, "buyer"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("uninvited buyer quote: %v", err)
	}
	if _, err := p.SubmitVendorQuote(ctx, outsider, r.ID, QuoteInput{Lines: []QuoteLineInput{{RfqLineID: l1, UnitPrice: 1}}}, "o"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("uninvited portal quote: %v", err)
	}
	if _, err := p.GetPortalRfq(ctx, outsider, r.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("uninvited portal read: %v", err)
	}

	// Vendor B self-submits through the portal, then revises (one quote).
	uid := uuid.NewString()
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET platform_user_id = $2 WHERE id = $1`, b, uid); err != nil {
		t.Fatal(err)
	}
	vid, err := p.PortalVendorID(ctx, uid)
	if err != nil || vid != b {
		t.Fatalf("portal vendor = %q %v", vid, err)
	}
	if _, err := p.SubmitVendorQuote(ctx, b, r.ID, QuoteInput{Currency: "UGX", Lines: []QuoteLineInput{{RfqLineID: l1, UnitPrice: 120}}}, "b@x"); err != nil {
		t.Fatal(err)
	}
	pr, err := p.SubmitVendorQuote(ctx, b, r.ID, QuoteInput{Currency: "UGX", Lines: []QuoteLineInput{
		{RfqLineID: l1, UnitPrice: 90}, {RfqLineID: l2, UnitPrice: 600, Qty: 2}}}, "b@x")
	if err != nil {
		t.Fatal(err)
	}
	if pr.MyQuote == nil || pr.MyQuote.Amount == nil || *pr.MyQuote.Amount != 2100 || pr.MyQuote.SubmittedBy != "vendor" || !pr.Open {
		t.Fatalf("vendor's own view = %+v", pr.MyQuote)
	}
	list, err := p.ListPortalRfqs(ctx, b)
	if err != nil || len(list) != 1 || list[0].ID != r.ID || len(list[0].Lines) != 2 {
		t.Fatalf("portal list = %+v %v", list, err)
	}

	// Sealed: buyers see no prices, cannot evaluate or award; the audit trail
	// carries no amount.
	quotes, err := p.ListRfqQuotes(ctx, r.ID)
	if err != nil || len(quotes) != 2 {
		t.Fatalf("quotes = %+v %v", quotes, err)
	}
	for _, q := range quotes {
		if q.Amount != nil || q.SealedUntil == nil {
			t.Fatalf("sealed quote leaked: %+v", q)
		}
	}
	var leaked int
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_entries WHERE action = 'quote' AND detail LIKE '%rfq=' || $1 || '%' AND detail LIKE '%amount=%'`, r.ID).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("%d audit rows carry a sealed amount", leaked)
	}
	if _, err := p.EvaluateRfq(ctx, r.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("evaluate while sealed: %v", err)
	}
	if _, err := p.AwardRfq(ctx, r.ID, qa.ID, "", "cheapest", "", nil, "buyer"); !errors.Is(err, ErrConflict) {
		t.Fatalf("award while sealed: %v", err)
	}

	// The due date passes: late quotes are refused, prices are visible.
	if _, err := p.pool.Exec(ctx, `UPDATE rfqs SET due_date = CURRENT_DATE - 1 WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SubmitVendorQuote(ctx, b, r.ID, QuoteInput{Lines: []QuoteLineInput{{RfqLineID: l1, UnitPrice: 1}}}, "b@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("late portal quote: %v", err)
	}
	if _, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: a, Lines: []QuoteLineInput{{RfqLineID: l1, UnitPrice: 1}}}, "buyer"); !errors.Is(err, ErrConflict) {
		t.Fatalf("late buyer quote: %v", err)
	}
	quotes, _ = p.ListRfqQuotes(ctx, r.ID)
	for _, q := range quotes {
		if q.Amount == nil || q.SealedUntil != nil {
			t.Fatalf("unsealed quote still masked: %+v", q)
		}
	}

	// Evaluation: A = 2000 (rank 1), B = 2100; per line B is cheaper on chairs.
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET qc_acceptance_rate = 0.97 WHERE id = $1`, a); err != nil {
		t.Fatal(err)
	}
	ev, err := p.EvaluateRfq(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Quotes) != 2 || ev.Quotes[0].QuoteID != qa.ID || ev.Quotes[0].Rank != 1 || ev.Quotes[0].Amount != 2000 ||
		ev.Quotes[0].QualityScore == nil || *ev.Quotes[0].QualityScore != 0.97 {
		t.Fatalf("quotes = %+v", ev.Quotes)
	}
	if len(ev.Lines) != 2 || len(ev.Lines[0].Offers) != 2 || ev.Lines[0].LowestQuoteID == nil || *ev.Lines[0].LowestQuoteID == qa.ID ||
		ev.Lines[1].LowestQuoteID == nil || *ev.Lines[1].LowestQuoteID != qa.ID {
		t.Fatalf("lines = %+v", ev.Lines)
	}

	// Award needs a justification, and copies the quote lines into the PO.
	if _, err := p.AwardRfq(ctx, r.ID, qa.ID, "", "  ", "", nil, "buyer"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("award without justification: %v", err)
	}
	po, err := p.AwardRfq(ctx, r.ID, qa.ID, "", "lowest total, faster lead time", "", nil, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if po.VendorID != a || po.Total != 2000 || len(po.Items) != 2 || po.Items[0].ItemID != f.items[0] || po.Items[0].Qty != 10 ||
		po.Items[0].Price != 100 || po.Items[1].Qty != 2 || po.RequisitionID != f.reqID || po.BudgetID != f.budgetID || po.DocNo == "" {
		t.Fatalf("awarded PO = %+v", po)
	}
	got, err := p.GetRfq(ctx, r.ID)
	if err != nil || got.Status != "Awarded" || got.AwardJustification != "lowest total, faster lead time" || deref(got.AwardedQuoteID) != qa.ID {
		t.Fatalf("rfq after award = %+v %v", got, err)
	}
	// Receipt status works off the copied lines.
	if _, err := p.CreateGrn(ctx, a, &po.ID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 10, UnitPrice: 100}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	if after, _ := p.GetPurchaseOrder(ctx, po.ID); after.Status != "Partially Received" || after.Items[0].ReceivedQty != 10 {
		t.Fatalf("po after receipt = %+v", after)
	}
}

func TestAwardNeedsCatalogueItemsAndLinesAreFrozenOnceQuoted(t *testing.T) {
	p, ctx := testProcurement(t)
	f := tenderSetup(t, p, ctx, 1)
	unsealed := false
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Service", RequisitionID: f.reqID, Invited: f.vendors, Sealed: &unsealed,
		Lines: []RfqLineInput{{Description: "Cleaning", Qty: 1, UOM: "month"}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: f.vendors[0], Lines: []QuoteLineInput{{RfqLineID: r.Lines[0].ID, UnitPrice: 50}}}, "buyer")
	if err != nil || q.Amount == nil || *q.Amount != 50 {
		t.Fatalf("unsealed quote = %+v %v", q, err)
	}
	newLines := []RfqLineInput{{Description: "Other", Qty: 2}}
	if _, err := p.UpdateRfq(ctx, r.ID, nil, nil, nil, nil, nil, nil, &newLines, nil, "buyer"); !errors.Is(err, ErrConflict) {
		t.Fatalf("lines edit after a quote: %v", err)
	}
	if _, err := p.AwardRfq(ctx, r.ID, q.ID, "", "only bidder", "", nil, "buyer"); !errors.Is(err, ErrInvalidArgument) ||
		!strings.Contains(err.Error(), "no catalogue item") {
		t.Fatalf("award of an item-less line: %v", err)
	}
}
