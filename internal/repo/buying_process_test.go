package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

func holdsAll(string) bool  { return true }
func holdsNone(string) bool { return false }

func wantRefused(t *testing.T, err, kind error, says string) {
	t.Helper()
	if !errors.Is(err, kind) || !strings.Contains(err.Error(), says) {
		t.Fatalf("got %v, want %v saying %q", err, kind, says)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func withRules(p *Procurement, change func(*Controls)) {
	c := DefaultControls()
	change(&c)
	p.SetControls(c)
}

func TestCashCheckHoldsApprovalOnlyWhenTheRuleIsOn(t *testing.T) {
	p, ctx := testProcurement(t)
	request := func() string {
		dept := uniqueDept()
		b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1_000_000, dept, "t")
		must(t, err)
		r, err := p.CreateRequisition(ctx, "Chairs", dept, "req@x", "", "", nil, 1000, "UGX", b.ID, "", "req@x")
		must(t, err)
		return r.ID
	}
	approve := func(id string) error {
		_, _, err := p.ApproveRequisitionTier(ctx, id, "boss@x", holdsAll, "")
		return err
	}
	must(t, approve(request())) // rule off

	withRules(p, func(c *Controls) { c.RequireCashCheck = true })
	id := request()
	wantRefused(t, approve(id), ErrConflict, "not checked the cash")
	wantRefused(t, p.SaveCashCheck(ctx, id, "waiting", nil, " ", "fin@x"), ErrInvalidArgument, "reason")
	wantRefused(t, p.SaveCashCheck(ctx, id, "maybe", nil, "", "fin@x"), ErrInvalidArgument, "Choose")
	wantRefused(t, p.SaveCashCheck(ctx, id, "confirmed", nil, "", "req@x"), ErrForbidden, "other than the requester")
	wantRefused(t, p.SaveCashCheck(ctx, uuid.NewString(), "confirmed", nil, "", "fin@x"), ErrNotFound, "")
	must(t, p.SaveCashCheck(ctx, id, "stopped", nil, "No cash", "fin@x"))
	wantRefused(t, approve(id), ErrConflict, "not confirmed")
	day := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	must(t, p.SaveCashCheck(ctx, id, "confirmed", &day, "", "fin@x"))
	if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET total = 1500 WHERE id::text = $1`, id); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, approve(id), ErrConflict, "amount has changed")
	must(t, p.SaveCashCheck(ctx, id, "confirmed", &day, "", "fin@x"))
	must(t, approve(id))
	wantRefused(t, p.SaveCashCheck(ctx, id, "stopped", nil, "late", "fin@x"), ErrConflict, "not waiting for approval")

	all, err := p.GetBuyingProcess(ctx)
	must(t, err)
	n := 0
	for _, c := range all.CashChecks {
		if c.RequisitionID == id {
			n++
			if c.Result != "confirmed" || c.Amount != 1500 || c.PayBy != "2027-02-01" || c.By != "fin@x" || c.At == "" {
				t.Fatalf("%+v", c)
			}
		}
	}
	if n != 1 || !all.Rules.RequireCashCheck || all.Rules.PettyCashLimit != 500_000 {
		t.Fatalf("%d checks, rules %+v", n, all.Rules)
	}
}

func TestDeskChainWaitsForCashAtItsLastDesk(t *testing.T) {
	ctx, f := deskTestPool(t)
	withRules(f.p, func(c *Controls) { c.RequireCashCheck = true })
	id, _, requester := f.newRequisition(ctx, 1000)
	if _, err := f.p.OpenDeskChain(ctx, id, ChainRequisition, requester, nil); err != nil {
		t.Fatal(err)
	}
	_, err := f.p.ApplyDeskTransition(ctx, id, func(e *approvalchain.Engine, s approvalchain.State) (approvalchain.State, error) {
		return e.Submit(s, approvalchain.ActorWithRole(requester, "Requester"))
	})
	must(t, err)
	step := func() (approvalchain.State, error) {
		return f.p.ApplyDeskTransition(ctx, id, func(e *approvalchain.Engine, s approvalchain.State) (approvalchain.State, error) {
			a := approvalchain.ActorWithRole("desk-"+uuid.NewString(), "Administrator")
			a.Admin = true
			return e.Advance(s, a, "")
		})
	}
	desks, held := 0, false
	for desks < 10 {
		s, err := step()
		if err != nil {
			wantRefused(t, err, ErrConflict, "not checked the cash")
			if held || desks == 0 {
				t.Fatalf("held at desk %d, held before: %v", desks, held)
			}
			held = true
			must(t, f.p.SaveCashCheck(ctx, id, "confirmed", nil, "", "fin@x"))
			continue
		}
		desks++
		if s.Status == approvalchain.StatusApproved {
			if !held {
				t.Fatal("approved without a cash check")
			}
			return
		}
	}
	t.Fatal("never approved")
}

// openTender is an RFQ with two offers, past its due date.
func openTender(t *testing.T, p *Procurement, ctx context.Context) (rfq string, quotes []string, f tenderFixture) {
	t.Helper()
	f = tenderSetup(t, p, ctx, 2)
	due := time.Now().UTC().Add(24 * time.Hour)
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Chairs", RequisitionID: f.reqID, Invited: f.vendors, DueDate: &due,
		Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 10}}}, "buyer@x")
	must(t, err)
	wantRefused(t, p.RecordRfqOpening(ctx, r.ID, []string{"Ann", "Ben"}, "", "buyer@x"), ErrConflict, "not open yet")
	must(t, p.SetRfqMethod(ctx, r.ID, "Tender", "buyer@x"))
	wantRefused(t, p.SetRfqMethod(ctx, r.ID, "Lottery", "buyer@x"), ErrInvalidArgument, "Choose")
	for i, v := range f.vendors {
		q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: v, Currency: "UGX", Lines: []QuoteLineInput{{RfqLineID: r.Lines[0].ID, UnitPrice: float64(90 + i*10), Qty: 10}}}, "buyer@x")
		must(t, err)
		quotes = append(quotes, q.ID)
	}
	wantRefused(t, p.SetRfqMethod(ctx, r.ID, "RFP", "buyer@x"), ErrConflict, "already answered")
	wantRefused(t, p.RecommendAward(ctx, r.ID, quotes[:1], "Cheapest", "buyer@x"), ErrConflict, "not open yet")
	if _, err := p.pool.Exec(ctx, `UPDATE rfqs SET due_date = due_date - 3 WHERE id::text = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	return r.ID, quotes, f
}

func TestCommitteeOpensRecommendsAndOnlyTheApprovedOfferIsAwarded(t *testing.T) {
	p, ctx := testProcurement(t)
	rfq, quotes, _ := openTender(t, p, ctx)
	withRules(p, func(c *Controls) { c.RequireAwardApproval = true })
	award := func(quote string) error {
		_, err := p.AwardRfq(ctx, rfq, quote, "", "best", "", nil, "buyer@x")
		return err
	}
	decide := func(yes bool, note, who string, holds func(string) bool) error {
		return p.DecideAward(ctx, rfq, yes, note, who, holds)
	}

	wantRefused(t, p.RecordRfqOpening(ctx, rfq, []string{"Ann", " ann "}, "", "buyer@x"), ErrInvalidArgument, "two different people")
	must(t, p.RecordRfqOpening(ctx, rfq, []string{"Ann", "", "Ben"}, "All sealed", "buyer@x"))
	wantRefused(t, p.RecordRfqOpening(ctx, rfq, []string{"Ann", "Ben"}, "", "buyer@x"), ErrConflict, "already recorded")

	wantRefused(t, award(quotes[0]), ErrConflict, "needs an approved recommendation")
	wantRefused(t, decide(true, "", "gm@x", holdsAll), ErrConflict, "no recommended award")
	wantRefused(t, p.RecommendAward(ctx, rfq, nil, "why", "buyer@x"), ErrInvalidArgument, "Choose the offer")
	wantRefused(t, p.RecommendAward(ctx, rfq, []string{uuid.NewString()}, "why", "buyer@x"), ErrInvalidArgument, "not on this request")
	must(t, p.RecommendAward(ctx, rfq, quotes[1:], "Better quality", "buyer@x"))
	wantRefused(t, award(quotes[1]), ErrConflict, "needs an approved recommendation")
	wantRefused(t, decide(true, "", "buyer@x", holdsAll), ErrForbidden, "other than the person who recommended")
	wantRefused(t, decide(true, "", "gm@x", holdsNone), ErrForbidden, "must be decided by")
	wantRefused(t, decide(false, "", "gm@x", holdsAll), ErrInvalidArgument, "reason")
	must(t, decide(false, "Too dear", "gm@x", holdsAll))
	must(t, p.RecommendAward(ctx, rfq, quotes[:1], "Cheaper", "buyer@x"))
	must(t, decide(true, "", "gm@x", holdsAll))
	wantRefused(t, p.RecommendAward(ctx, rfq, quotes[1:], "Again", "buyer@x"), ErrConflict, "already approved")
	wantRefused(t, award(quotes[1]), ErrConflict, "not the one that was approved")
	if _, err := p.pool.Exec(ctx, `UPDATE rfq_recommendations SET amounts = jsonb_build_object($2::text, 899) WHERE rfq_id::text = $1`, rfq, quotes[0]); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, award(quotes[0]), ErrConflict, "higher than the amount")
	if _, err := p.pool.Exec(ctx, `UPDATE rfq_recommendations SET amounts = jsonb_build_object($2::text, 900) WHERE rfq_id::text = $1`, rfq, quotes[0]); err != nil {
		t.Fatal(err)
	}
	must(t, award(quotes[0]))
	wantRefused(t, p.RecommendAward(ctx, rfq, quotes[1:], "Late", "buyer@x"), ErrConflict, "already awarded")

	all, err := p.GetBuyingProcess(ctx)
	must(t, err)
	for _, r := range all.Rfqs {
		if r.RfqID == rfq {
			if r.Method != "Tender" || r.Opening == nil || len(r.Opening.Members) != 2 || r.Opening.Offers != 2 ||
				r.Recommendation == nil || r.Recommendation.Status != "approved" || r.Recommendation.Amounts[quotes[0]] != 900 ||
				r.Recommendation.BaseTotal != 900 || r.Recommendation.DecidedBy != "gm@x" {
				t.Fatalf("%+v %+v", r.Opening, r.Recommendation)
			}
			return
		}
	}
	t.Fatal("the RFQ is missing")
}

func TestSplitAwardNeedsTheApprovedOffersToo(t *testing.T) {
	p, ctx := testProcurement(t)
	rfq, quotes, f := openTender(t, p, ctx)
	r, err := p.GetRfq(ctx, rfq)
	must(t, err)
	split := func() error {
		_, err := p.AwardRfqSplit(ctx, rfq, SplitAwardInput{Justification: "best", Assignments: []SplitAssignment{{RfqLineID: r.Lines[0].ID, VendorID: f.vendors[0]}}}, "buyer@x")
		return err
	}
	withRules(p, func(c *Controls) { c.RequireAwardApproval = true })
	wantRefused(t, split(), ErrConflict, "needs an approved recommendation")
	must(t, p.RecommendAward(ctx, rfq, quotes, "Share it", "buyer@x"))
	must(t, p.DecideAward(ctx, rfq, true, "", "gm@x", holdsAll))
	must(t, split())
}

func TestOrderFileClosesOnceEverythingIsPaid(t *testing.T) {
	p, ctx, f, _ := landedFixture(t)
	bill := func(status string) {
		_, err := p.pool.Exec(ctx, `INSERT INTO invoices (vendor_id, po_id, amount, currency, status) VALUES ($1::uuid, $2::uuid, 10, 'UGX', $3)`, f.vendorID, f.poID, status)
		must(t, err)
	}
	closeIt := func(agrees bool) error { return p.CloseOrderFile(ctx, f.poID, agrees, "Done", "buyer@x") }
	wantRefused(t, closeIt(false), ErrInvalidArgument, "statement")
	wantRefused(t, closeIt(true), ErrConflict, "every invoice")
	bill("Rejected")
	wantRefused(t, closeIt(true), ErrConflict, "every invoice")
	bill("Paid")
	bill("Part paid")
	wantRefused(t, closeIt(true), ErrConflict, "every invoice")
	_, err := p.pool.Exec(ctx, `UPDATE invoices SET status = 'Paid' WHERE po_id::text = $1 AND status = 'Part paid'`, f.poID)
	must(t, err)
	must(t, closeIt(true))
	wantRefused(t, closeIt(true), ErrConflict, "already closed")
	wantRefused(t, p.CloseOrderFile(ctx, uuid.NewString(), true, "", "x"), ErrNotFound, "")
}

func TestPettyCashNeedsThreePeopleAndAReceipt(t *testing.T) {
	p, ctx := outboxProcurement(t)
	in := PettyCashInput{Dept: "Stores", Supplier: "Shop " + uuid.NewString(), Purpose: "Batteries", Amount: 20_000, SpentOn: time.Now().UTC().AddDate(0, 0, -1)}
	with := func(change func(*PettyCashInput)) error {
		x := in
		change(&x)
		_, err := p.CreatePettyCash(ctx, x, "ann@x")
		return err
	}
	wantRefused(t, with(func(x *PettyCashInput) { x.Amount = 500_000.01 }), ErrInvalidArgument, "up to UGX 500000")
	wantRefused(t, with(func(x *PettyCashInput) { x.Amount = 0 }), ErrInvalidArgument, "amount")
	wantRefused(t, with(func(x *PettyCashInput) { x.Purpose = " " }), ErrInvalidArgument, "Fill in")
	wantRefused(t, with(func(x *PettyCashInput) { x.SpentOn = time.Now().AddDate(0, 0, 3) }), ErrInvalidArgument, "future")

	approved := func() string {
		v, err := p.CreatePettyCash(ctx, in, "ann@x")
		must(t, err)
		if !strings.HasPrefix(v.DocNo, "PC-") || v.Status != PettyCashPending || v.RequestedBy != "ann@x" {
			t.Fatalf("%+v", v)
		}
		_, err = p.DecidePettyCash(ctx, v.ID, true, "", "ann@x", holdsAll)
		wantRefused(t, err, ErrForbidden, "other than the person who asked")
		_, err = p.DecidePettyCash(ctx, v.ID, true, "", "ben@x", holdsNone)
		wantRefused(t, err, ErrForbidden, "must be decided by")
		_, err = p.DecidePettyCash(ctx, v.ID, false, "", "ben@x", holdsAll)
		wantRefused(t, err, ErrInvalidArgument, "reason")
		_, err = p.PayPettyCash(ctx, v.ID, "R1", "cat@x")
		wantRefused(t, err, ErrConflict, "pending approval")
		_, err = p.DecidePettyCash(ctx, v.ID, true, "ok", "ben@x", holdsAll)
		must(t, err)
		return v.ID
	}
	id := approved()
	_, err := p.PayPettyCash(ctx, id, " ", "cat@x")
	wantRefused(t, err, ErrInvalidArgument, "No receipt")
	for _, who := range []string{"ann@x", "ben@x"} {
		_, err = p.PayPettyCash(ctx, id, "R1", who)
		wantRefused(t, err, ErrForbidden, "must pay")
	}
	v, err := p.PayPettyCash(ctx, id, "R1", "cat@x")
	must(t, err)
	sent := outboxPayloads(t, p, ctx, "procurement.petty_cash.paid", id)
	if len(sent) != 1 {
		t.Fatalf("%d events for finance, want one", len(sent))
	}
	if d := sent[0]; d["voucher_no"] != v.DocNo || d["receipt_no"] != "R1" || d["currency"] != "UGX" || d["dept"] != v.Dept || d["amount"] != fmt.Sprintf("%.2f", v.Amount) {
		t.Fatalf("event %v", d)
	}
	if v.Status != PettyCashPaid || v.ReceiptNo != "R1" || v.PaidBy != "cat@x" || v.PaidAt == "" {
		t.Fatalf("%+v", v)
	}
	_, err = p.PayPettyCash(ctx, approved(), "r1", "cat@x")
	wantRefused(t, err, ErrConflict, "already used")
	rows, err := p.ListPettyCash(ctx)
	must(t, err)
	if len(rows) < 2 {
		t.Fatalf("%d vouchers", len(rows))
	}
}

// Large invoices need the permission of the top order band; 0 turns it off.
func TestLargeInvoicesNeedTheTopApprover(t *testing.T) {
	p, ctx := testProcurement(t)
	matched := func(price float64) string {
		t.Helper()
		f := p3PO(t, p, ctx, [2]float64{1, price})
		_, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 1})
		must(t, err)
		inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, price, "UGX", nil, nil, "", nil, InvoiceTax{}, "clerk@x")
		must(t, err)
		return inv.ID
	}
	c := DefaultControls()
	c.CEOInvoiceFrom = 1000
	p.SetControls(c)
	_, err := p.ApproveInvoice(ctx, matched(999), "ap@x", holdsNone)
	must(t, err)
	large := matched(1000)
	_, err = p.ApproveInvoice(ctx, large, "ap@x", holdsNone)
	wantRefused(t, err, ErrForbidden, "1000 or more must be approved by")
	_, err = p.ApproveInvoice(ctx, large, "ceo@x", func(code string) bool { return code == "procurement.approve_purchase_order_tier3" })
	must(t, err)
	c.CEOInvoiceFrom = 0
	p.SetControls(c)
	_, err = p.ApproveInvoice(ctx, matched(5000), "ap@x", holdsNone)
	must(t, err)
}
