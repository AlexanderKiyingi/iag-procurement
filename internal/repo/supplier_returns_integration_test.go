package repo

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Supplier returns and claim notes (plan 2.3, 2.4). Require TEST_DATABASE_URL.

// returnFixture is an order of one line (qty at 100 each) with qtyReceived
// posted on a receipt.
type returnFixture struct {
	p3Fixture
	grnID  string
	lineID int
}

func receivedOrder(t *testing.T, p *Procurement, ctx context.Context, qty, received float64) returnFixture {
	t.Helper()
	f := returnFixture{p3Fixture: p3PO(t, p, ctx, [2]float64{qty, 100})}
	g, err := receive(p, ctx, f.p3Fixture, "Posted", models.GrnLine{ItemID: f.items[0], Qty: received})
	if err != nil {
		t.Fatal(err)
	}
	f.grnID = g.ID
	if err := p.pool.QueryRow(ctx, `SELECT id FROM grn_lines WHERE grn_id::text = $1`, g.ID).Scan(&f.lineID); err != nil {
		t.Fatal(err)
	}
	return f
}

// sendReturn draws up, approves (by another person) and sends a return.
func sendReturn(t *testing.T, p *Procurement, ctx context.Context, f returnFixture, qty float64, outcome string) *SupplierReturn {
	t.Helper()
	r, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID, Outcome: outcome,
		Lines: []SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: qty, Reason: "damaged"}}}, "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApproveSupplierReturn(ctx, r.ID, "boss@x"); err != nil {
		t.Fatal(err)
	}
	if r, err = p.SendSupplierReturn(ctx, r.ID, "clerk@x"); err != nil || r.Status != ReturnSent {
		t.Fatalf("%+v %v", r, err)
	}
	return r
}

func TestSupplierReturnReplaceKeepsTheOrderOpen(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	if s := readReceiptState(t, p, ctx, f.p3Fixture); s.status != "Received" || s.spent != 1000 || s.committed != 0 {
		t.Fatalf("before: %+v", s)
	}
	// Drawn up and approved by different people, in order.
	r, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID, Notes: "cracked", Lines: []SupplierReturnLineInput{
		{ItemID: f.items[0], Qty: 4, Reason: "damaged"}}}, "clerk@x")
	if err != nil || r.Status != ReturnDraft || r.Outcome != OutcomeReplace || r.Total != 400 || r.DocNo == "" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := p.SendSupplierReturn(ctx, r.ID, "clerk@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("send before approval: %v", err)
	}
	if _, err := p.ApproveSupplierReturn(ctx, r.ID, " Clerk@X"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("own return: %v", err)
	}
	if _, err := p.ApproveSupplierReturn(ctx, r.ID, "boss@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateSupplierReturn(ctx, r.ID, SupplierReturnPatch{}, "clerk@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("edit after approval: %v", err)
	}
	if r, err = p.SendSupplierReturn(ctx, r.ID, "clerk@x"); err != nil || r.Status != ReturnSent || r.SentBy != "clerk@x" {
		t.Fatalf("%+v %v", r, err)
	}
	// Received quantity and budget spend come down; the value is committed
	// again because the order is open for it.
	s := readReceiptState(t, p, ctx, f.p3Fixture)
	if s.status != "Partially Received" || s.qty[0] != 6 || s.spent != 600 || s.committed != 400 {
		t.Fatalf("after: %+v", s)
	}
	ev := outboxPayloads(t, p, ctx, "procurement.return.posted", r.ID)
	if len(ev) != 1 || ev[0]["amount"] != "400.00" || ev[0]["inventory_value"] != "400.00" || ev[0]["outcome"] != "replace" ||
		ev[0]["po_id"] != f.poID || ev[0]["return_no"] != r.DocNo || ev[0]["quantity"] != "4" {
		t.Fatalf("event = %v", ev)
	}
	lines, _ := ev[0]["lines"].([]any)
	if len(lines) != 1 || lines[0].(map[string]any)["qty"].(float64) != 4 || lines[0].(map[string]any)["reason"] != "damaged" {
		t.Fatalf("lines = %v", ev[0]["lines"])
	}
	if r, err = p.SettleSupplierReturn(ctx, r.ID, "clerk@x"); err != nil || r.Status != ReturnSettled {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := p.CancelSupplierReturn(ctx, r.ID, "clerk@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel a settled return: %v", err)
	}

	// The replacement is received on the same order; more than was ordered is not.
	if _, err := receive(p, ctx, f.p3Fixture, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 5}); !errors.Is(err, ErrConflict) {
		t.Fatalf("over the order: %v", err)
	}
	if _, err := receive(p, ctx, f.p3Fixture, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 4}); err != nil {
		t.Fatal(err)
	}
	if s := readReceiptState(t, p, ctx, f.p3Fixture); s.status != "Received" || s.qty[0] != 10 || s.spent != 1000 || s.committed != 0 {
		t.Fatalf("replaced: %+v", s)
	}
}

func TestSupplierReturnCloseGivesBudgetBack(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 6) // 600 spent, 400 still committed
	sendReturn(t, p, ctx, f, 2, OutcomeClose)
	s := readReceiptState(t, p, ctx, f.p3Fixture)
	if s.qty[0] != 4 || s.spent != 400 || s.committed != 400 || s.status != "Partially Received" {
		t.Fatalf("after close: %+v", s)
	}
	po, err := p.GetPurchaseOrder(ctx, f.poID)
	if err != nil || po.Items[0].ClosedQty != 2 || po.Items[0].MaxQty != 8 {
		t.Fatalf("%+v %v", po, err)
	}
	// The order no longer expects the 2 that went back: 4 more, not 6.
	if _, err := receive(p, ctx, f.p3Fixture, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 5}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expecting more than the order now does: %v", err)
	}
	if _, err := receive(p, ctx, f.p3Fixture, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 4}); err != nil {
		t.Fatal(err)
	}
	s = readReceiptState(t, p, ctx, f.p3Fixture)
	if s.status != "Received" || s.qty[0] != 8 || s.spent != 800 || s.committed != 0 {
		t.Fatalf("closed order: %+v", s)
	}
}

func TestSupplierReturnRefusals(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	line := func(q float64) []SupplierReturnLineInput {
		return []SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: q, Reason: "expired"}}
	}
	if _, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID, Lines: line(11)}, "a@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("more than received: %v", err)
	}
	for name, in := range map[string]SupplierReturnInput{
		"no lines":    {GrnID: f.grnID},
		"zero":        {GrnID: f.grnID, Lines: line(0)},
		"bad reason":  {GrnID: f.grnID, Lines: []SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: 1, Reason: "changed my mind"}}},
		"bad outcome": {GrnID: f.grnID, Outcome: "refund", Lines: line(1)},
		"other line":  {GrnID: f.grnID, Lines: []SupplierReturnLineInput{{GrnLineID: f.lineID + 99999, Qty: 1, Reason: "damaged"}}},
	} {
		if _, err := p.CreateSupplierReturn(ctx, in, "a@x"); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: uuid.NewString(), Lines: line(1)}, "a@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such receipt: %v", err)
	}
	draft, err := receive(p, ctx, f.p3Fixture, "Draft")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: draft.ID, Lines: line(1)}, "a@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("receipt not posted: %v", err)
	}

	// Returned <= received - already returned, counting returns not yet sent.
	r1, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID, Lines: line(7)}, "a@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID, Lines: line(4)}, "a@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("over what is left: %v", err)
	}
	// A cancelled return frees its quantity.
	if _, err := p.CancelSupplierReturn(ctx, r1.ID, "a@x"); err != nil {
		t.Fatal(err)
	}
	r2, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID, Lines: line(10)}, "a@x")
	if err != nil {
		t.Fatal(err)
	}
	// A draft return edits in place, within the same limit.
	if _, err := p.UpdateSupplierReturn(ctx, r2.ID, SupplierReturnPatch{Lines: &[]SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: 11, Reason: "damaged"}}}, "a@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("edit over the limit: %v", err)
	}
	out := "close"
	notes := "all of it"
	if r2, err = p.UpdateSupplierReturn(ctx, r2.ID, SupplierReturnPatch{Outcome: &out, Notes: &notes, Lines: &[]SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: 3, Reason: "damaged"}}}, "a@x"); err != nil ||
		r2.Outcome != "close" || r2.Total != 300 || r2.Notes != "all of it" {
		t.Fatalf("%+v %v", r2, err)
	}

	// A receipt with a return cannot be un-posted, changed or deleted.
	status := "Draft"
	if _, err := p.UpdateGrn(ctx, f.grnID, nil, nil, nil, nil, &status, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("un-post with an open return: %v", err)
	}
	if err := p.DeleteGrn(ctx, f.grnID, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete with an open return: %v", err)
	}
	if _, err := p.ApproveSupplierReturn(ctx, r2.ID, "boss@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SendSupplierReturn(ctx, r2.ID, "a@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateGrn(ctx, f.grnID, nil, nil, nil, nil, &status, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("un-post after the goods went back: %v", err)
	}
	if err := p.DeleteGrn(ctx, f.grnID, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete after the goods went back: %v", err)
	}
	if s := readReceiptState(t, p, ctx, f.p3Fixture); s.qty[0] != 7 || s.spent != 700 {
		t.Fatalf("refusals changed the order: %+v", s)
	}
	// With only a cancelled return left, the return no longer stands in the
	// way, but a posted receipt is never un-posted: it is reversed or its
	// goods go back on a return.
	g2 := receivedOrder(t, p, ctx, 5, 5)
	c, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: g2.grnID, Lines: []SupplierReturnLineInput{{GrnLineID: g2.lineID, Qty: 1, Reason: "damaged"}}}, "a@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CancelSupplierReturn(ctx, c.ID, "a@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateGrn(ctx, g2.grnID, nil, nil, nil, nil, &status, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "cannot be un-posted") {
		t.Fatalf("un-post with only a cancelled return: %v", err)
	}
}

// Two people returning more than was received between them: one gets through.
func TestSupplierReturnsTogetherStayWithinWhatWasReceived(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID,
				Lines: []SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: 4, Reason: "damaged"}}}, "a@x")
		}()
	}
	wg.Wait()
	ok := 0
	for _, e := range errs {
		switch {
		case e == nil:
			ok++
		case !errors.Is(e, ErrConflict):
			t.Fatalf("unexpected: %v", e)
		}
	}
	if ok != 2 {
		t.Fatalf("%d returns of 4 got through a receipt of 10, want 2", ok)
	}
}

// A claim note is raised for an invoice that already billed returned goods; the
// invoice match counts net received and net invoiced.
func TestClaimNoteForABookedInvoice(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	no := "INV-" + uuid.NewString()[:8]
	vat := InvoiceTax{VatAmount: 180}
	inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 1180, "UGX", nil, &no, "", nil, vat, "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApproveInvoice(ctx, inv.ID, "boss@x", holdsAll); err != nil {
		t.Fatal(err)
	}
	// A second invoice entered earlier would have matched; now goods go back.
	pending, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 100, "UGX", nil, nil, "", nil, InvoiceTax{}, "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	r := sendReturn(t, p, ctx, f, 4, OutcomeReplace)
	if len(r.ClaimNotes) != 1 {
		t.Fatalf("claim notes = %+v", r.ClaimNotes)
	}
	c := r.ClaimNotes[0]
	if c.NetAmount != 400 || c.Amount != 472 || c.InvoiceNo != no || c.Quantity != 4 || c.DocNo == "" || c.ReturnDocNo != r.DocNo {
		t.Fatalf("claim = %+v", c)
	}
	ev := outboxPayloads(t, p, ctx, "procurement.claim_note.raised", c.DocNo)
	if len(ev) != 1 || ev[0]["claimRef"] != c.DocNo || ev[0]["invoiceRef"] != no || ev[0]["amount"] != "472.00" ||
		ev[0]["vendorRef"] != f.vendorID || ev[0]["poRef"] != f.poID || ev[0]["currency"] != "UGX" {
		t.Fatalf("event = %v", ev)
	}
	// Asking again raises nothing more.
	again, err := p.RaiseClaimNotes(ctx, r.ID, "clerk@x")
	if err != nil || len(again.ClaimNotes) != 1 {
		t.Fatalf("%+v %v", again, err)
	}
	if n := len(outboxPayloads(t, p, ctx, "procurement.claim_note.raised", c.DocNo)); n != 1 {
		t.Fatalf("claim event sent %d times", n)
	}
	// The pending invoice is re-matched against what is now received net.
	got, err := p.GetInvoice(ctx, pending.ID)
	if err != nil || got.ReceivedValue != 600 || got.InvoicedToDate != 600 {
		t.Fatalf("pending invoice: %+v %v", got, err)
	}
	// The replacement arrives and can be invoiced: the claim took 400 off what
	// the first invoice billed.
	if _, err := receive(p, ctx, f.p3Fixture, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 4}); err != nil {
		t.Fatal(err)
	}
	next, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 400, "UGX", nil, nil, "", nil, InvoiceTax{}, "clerk@x")
	if err != nil || next.MatchStatus != MatchMatched {
		t.Fatalf("replacement invoice: %+v %v", next, err)
	}
}

func TestNoClaimNoteWhenNothingWasBilledForTheReturnedGoods(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	// Only 600 billed: the 6 that stay cover it, so there is nothing to claim.
	inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 600, "UGX", nil, nil, "resolved", nil, InvoiceTax{}, "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE invoices SET status = 'Approved', approved_by = 'boss@x' WHERE id::text = $1`, inv.ID); err != nil {
		t.Fatal(err)
	}
	if r := sendReturn(t, p, ctx, f, 4, OutcomeReplace); len(r.ClaimNotes) != 0 {
		t.Fatalf("claim notes = %+v", r.ClaimNotes)
	}
	// No booked invoice at all: nothing either.
	g := receivedOrder(t, p, ctx, 3, 3)
	if r := sendReturn(t, p, ctx, g, 1, OutcomeReplace); len(r.ClaimNotes) != 0 {
		t.Fatalf("claim notes = %+v", r.ClaimNotes)
	}
}

func TestSupplierReturnMigrationRunsTwice(t *testing.T) {
	p, ctx := testProcurement(t)
	for _, f := range []string{"059_invoice_efris_number.sql", "060_supplier_returns.sql"} {
		sql, err := os.ReadFile("../../migrations/" + f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s again: %v", f, err)
		}
	}
}

// A receipt with a supplier return raised from it cannot be deleted: the
// return keeps it (ON DELETE RESTRICT). The delete is refused as a conflict
// with a reason, not a database error, and the receipt stays.
func TestReceiptWithAReturnCannotBeDeleted(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	if _, err := p.CreateSupplierReturn(ctx, SupplierReturnInput{GrnID: f.grnID,
		Lines: []SupplierReturnLineInput{{GrnLineID: f.lineID, Qty: 1, Reason: "damaged"}}}, "clerk@x"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteGrn(ctx, f.grnID, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete receipt with a return: %v, want a conflict", err)
	}
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM grns WHERE id::text = $1`, f.grnID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("receipt gone after a refused delete: n=%d err=%v", n, err)
	}
}
