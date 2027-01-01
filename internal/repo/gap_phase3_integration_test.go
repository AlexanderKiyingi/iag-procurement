package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Phase 3 of the procurement gap plan: receipt, match, invoice, payment.
// Requires TEST_DATABASE_URL.

type p3Fixture struct {
	vendorID, budgetID, dept, poID string
	items                          []string
}

// p3PO creates a vendor, len(qtyPrice) items and an auto-approved PO with one
// line per item.
func p3PO(t *testing.T, p *Procurement, ctx context.Context, qtyPrice ...[2]float64) p3Fixture {
	t.Helper()
	p.SetApprovalThreshold(1_000_000_000)
	f := p3Fixture{dept: uniqueDept()}
	v, err := p.CreateVendor(ctx, "V "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "NET30", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	f.vendorID = v.ID
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 10_000_000, f.dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	f.budgetID = b.ID
	var lines []models.PoLine
	for _, qp := range qtyPrice {
		it, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Item", "Supplies", "ea", 0, 0, 0, "UGX", "", nil, "t")
		if err != nil {
			t.Fatal(err)
		}
		f.items = append(f.items, it.ID)
		lines = append(lines, models.PoLine{ItemID: it.ID, Qty: qp[0], Price: qp[1]})
	}
	po, err := p.CreatePurchaseOrder(ctx, f.vendorID, "P3", "UGX", f.budgetID, "", nil, lines, "buyer-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	f.poID = po.ID
	return f
}

func TestPOPatchEditsLinesInPlace(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 10}, [2]float64{1, 5})
	lineID := func(item string) (id int64) {
		t.Helper()
		_ = p.pool.QueryRow(ctx, `SELECT id FROM po_lines WHERE po_id = $1 AND item_id = $2`, f.poID, item).Scan(&id)
		return
	}
	first := lineID(f.items[0])
	extra, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Extra", "Supplies", "ea", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	lines := []models.PoLine{{ItemID: f.items[0], Qty: 3, Price: 10}, {ItemID: extra.ID, Qty: 1, Price: 1}}
	po, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, &lines, nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	if po.Total != 31 || len(po.Items) != 2 {
		t.Fatalf("patched = %+v", po)
	}
	if got := lineID(f.items[0]); got != first {
		t.Fatalf("kept line was re-inserted: id %d → %d", first, got)
	}
	if lineID(f.items[1]) != 0 {
		t.Fatal("removed line still present")
	}
	if po.BaseTotal == nil || *po.BaseTotal != 31 || po.Approval == nil {
		t.Fatalf("baseTotal/approval = %v %+v", po.BaseTotal, po.Approval)
	}

	// The changed total sent it back for approval; approve it by hand.
	if po.Status != "Pending Approval" {
		t.Fatalf("status after line edit = %s", po.Status)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Approved' WHERE id = $1`, f.poID); err != nil {
		t.Fatal(err)
	}
	// After a receipt the lines are frozen, and the received qty survives.
	if _, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 1, UnitPrice: 10}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, &lines, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("line edit after receipt: %v", err)
	}
	got, err := p.GetPurchaseOrder(ctx, f.poID)
	if err != nil || got.Items[0].ReceivedQty != 1 {
		t.Fatalf("received qty = %+v %v", got, err)
	}
}

func TestGrnStatusIsCanonicalAndPOMovesAreChecked(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 50})

	// "received" is Posted: stored canonical and recognised.
	g, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "received", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 1, UnitPrice: 50}}, false, "", "", "", "t")
	if err != nil {
		t.Fatal(err)
	}
	var status string
	var recognized float64
	if err := p.pool.QueryRow(ctx, `SELECT g.status, po.spent_recognized FROM grns g JOIN purchase_orders po ON po.id = g.po_id WHERE g.id = $1`, g.ID).
		Scan(&status, &recognized); err != nil {
		t.Fatal(err)
	}
	if status != "Posted" || recognized != 50 {
		t.Fatalf("status %q recognized %.2f", status, recognized)
	}
	// The QC hold applies to "RECEIVED" too.
	if _, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "RECEIVED", nil, nil, true, "Pending", "", "", "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("QC gate on 'RECEIVED': %v", err)
	}

	// Moving a posted receipt to another PO is refused…
	other := p3PO(t, p, ctx, [2]float64{1, 10})
	if _, err := p.UpdateGrn(ctx, g.ID, nil, &other.poID, nil, nil, nil, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("move posted grn: %v", err)
	}
	// …and a draft cannot be pointed at a PO that is not approved.
	draft, err := p.CreateGrn(ctx, f.vendorID, nil, "r", "draft", nil, nil, false, "", "", "", "t")
	if err != nil || draft.Status != "Draft" {
		t.Fatalf("draft = %+v %v", draft, err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Pending Approval' WHERE id = $1`, other.poID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateGrn(ctx, draft.ID, nil, &other.poID, nil, nil, nil, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("draft onto unapproved PO: %v", err)
	}
	posted := "POSTED"
	up, err := p.UpdateGrn(ctx, draft.ID, nil, &f.poID, nil, nil, &posted, nil, nil, nil, nil, nil, "t")
	if err != nil || up.Status != "Posted" {
		t.Fatalf("post via PATCH: %+v %v", up, err)
	}
}

func TestThreeWayMatchAgainstReceipts(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 50}) // PO 100, qty 2

	inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 50, "", nil, nil, "", nil, InvoiceTax{}, "ap")
	if err != nil {
		t.Fatal(err)
	}
	if inv.MatchStatus != MatchPendingGRN || inv.Currency != "UGX" {
		t.Fatalf("before receipt: %+v", inv)
	}
	// Half arrives: the open invoice re-matches without being touched.
	if _, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 1, UnitPrice: 50}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	got, err := p.GetInvoice(ctx, inv.ID)
	if err != nil || got.MatchStatus != MatchMatched || got.ReceivedValue != 50 {
		t.Fatalf("after receipt: %+v %v", got, err)
	}

	// Within the 2% tolerance matches; a wrong quantity does not.
	near, _ := p.CreateInvoice(ctx, f.vendorID, &f.poID, 50.9, "", nil, nil, "", nil, InvoiceTax{}, "ap")
	if near.MatchStatus != MatchMatched {
		t.Fatalf("1.8%% over: %s", near.MatchStatus)
	}
	three := 3.0
	qtyOff, _ := p.CreateInvoice(ctx, f.vendorID, &f.poID, 50, "", nil, nil, "", nil, InvoiceTax{Quantity: &three}, "ap")
	if qtyOff.MatchStatus != MatchQuantityVariance {
		t.Fatalf("qty 3 of 1 received: %s", qtyOff.MatchStatus)
	}
	// VAT is excluded from the comparison with the (net) received value.
	gross, _ := p.CreateInvoice(ctx, f.vendorID, &f.poID, 59, "", nil, nil, "", nil, InvoiceTax{VatAmount: 9}, "ap")
	if gross.MatchStatus != MatchMatched {
		t.Fatalf("59 incl. 9 VAT: %s", gross.MatchStatus)
	}

	// Vendor and currency are checked.
	stranger := p3PO(t, p, ctx, [2]float64{1, 1})
	wrongVendor, _ := p.CreateInvoice(ctx, stranger.vendorID, &f.poID, 50, "", nil, nil, "", nil, InvoiceTax{}, "ap")
	if wrongVendor.MatchStatus != MatchVendorMismatch || !wrongVendor.VendorMismatch {
		t.Fatalf("vendor: %+v", wrongVendor)
	}
	wrongCcy, _ := p.CreateInvoice(ctx, f.vendorID, &f.poID, 50, "USD", nil, nil, "", nil, InvoiceTax{}, "ap")
	if wrongCcy.MatchStatus != MatchCurrencyMismatch || !wrongCcy.CurrencyMismatch {
		t.Fatalf("currency: %+v", wrongCcy)
	}
	if _, err := p.ApproveInvoice(ctx, wrongVendor.ID, "boss", holdsAll); !errors.Is(err, ErrConflict) {
		t.Fatalf("approve vendor mismatch: %v", err)
	}

	// Approving one claims the receipt: the others re-match against nothing.
	if _, err := p.ApproveInvoice(ctx, inv.ID, "boss", holdsAll); err != nil {
		t.Fatal(err)
	}
	again, _ := p.GetInvoice(ctx, near.ID)
	if again.MatchStatus != MatchAmountVariance || again.InvoicedToDate != 50 {
		t.Fatalf("after approval of the first: %+v", again)
	}
	// Cumulative invoicing beyond the PO total is refused outright.
	over, _ := p.CreateInvoice(ctx, f.vendorID, &f.poID, 60, "", nil, nil, "", nil, InvoiceTax{}, "ap")
	if over.MatchStatus != MatchOverInvoiced {
		t.Fatalf("50 booked + 60 on a PO of 100: %s", over.MatchStatus)
	}
}

func TestInvoiceApprovalSendsToFinanceAndLocks(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{4, 25})
	if _, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 4, UnitPrice: 25}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	no := "SUP-" + uuid.NewString()[:8]
	inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 118, "", nil, &no, "", nil, InvoiceTax{VatAmount: 18, TaxCode: "VAT18"}, "ap")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(outboxPayloads(t, p, ctx, "procurement.invoice.received", no)); n != 0 {
		t.Fatalf("invoice.received on create: %d events (D5: approval only)", n)
	}
	approved, err := p.ApproveInvoice(ctx, inv.ID, "boss", holdsAll)
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != "Approved" || approved.ApprovedBy != "boss" {
		t.Fatalf("approved = %+v", approved)
	}
	evs := outboxPayloads(t, p, ctx, "procurement.invoice.received", no)
	if len(evs) != 1 {
		t.Fatalf("events = %d", len(evs))
	}
	e := evs[0]
	want := map[string]any{"documentRef": no, "vendorRef": f.vendorID, "amount": "118.00", "currency": "UGX", "poRef": f.poID,
		"vatAmount": "18.00", "taxCode": "VAT18", "quantity": "4", "dept": CanonicalDeptCode(f.dept), "costCenter": CanonicalDeptCode(f.dept)}
	for k, v := range want {
		if e[k] != v {
			t.Errorf("%s = %v, want %v", k, e[k], v)
		}
	}

	// Locked: PATCH and DELETE are 409, approving again too.
	amt := 1.0
	if _, err := p.UpdateInvoice(ctx, inv.ID, nil, nil, nil, &amt, nil, nil, nil, nil, nil, nil, InvoiceTaxPatch{}, "ap"); !errors.Is(err, ErrConflict) {
		t.Fatalf("patch approved: %v", err)
	}
	if err := p.DeleteInvoice(ctx, inv.ID, "ap"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete approved: %v", err)
	}
	if _, err := p.ApproveInvoice(ctx, inv.ID, "boss", holdsAll); !errors.Is(err, ErrConflict) {
		t.Fatalf("approve twice: %v", err)
	}
	// PATCH cannot approve.
	st := "approved"
	pending, _ := p.CreateInvoice(ctx, f.vendorID, &f.poID, 1, "", nil, nil, "", nil, InvoiceTax{}, "ap")
	if _, err := p.UpdateInvoice(ctx, pending.ID, nil, nil, nil, nil, nil, &st, nil, nil, nil, nil, InvoiceTaxPatch{}, "ap"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("patch status approved: %v", err)
	}

	// Finance's payment comes back on the same refs: Part paid, then Paid.
	if err := p.RecordVendorPayment(ctx, VendorPayment{DocumentRef: no, VendorRef: f.vendorID, PaymentRef: "PAY-" + uuid.NewString(), Amount: 18}); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.GetInvoice(ctx, inv.ID); got.Status != "Part paid" || got.AmountPaid != 18 {
		t.Fatalf("after part payment: %+v", got)
	}
}

func TestContractNotesRoundTrip(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{1, 1})
	c, err := p.CreateContract(ctx, f.vendorID, "Supply", nil, nil, 10, "", "", 0, "  renew in May  ", "t")
	if err != nil || c.Notes != "renew in May" {
		t.Fatalf("create = %+v %v", c, err)
	}
	n := "renewed"
	up, err := p.UpdateContract(ctx, c.ID, nil, nil, nil, nil, nil, nil, nil, nil, &n, "t")
	if err != nil || up.Notes != n {
		t.Fatalf("patch = %+v %v", up, err)
	}
	list, err := p.ListContracts(ctx, 10, 0, c.ID)
	if err != nil || len(list) != 1 || list[0].Notes != n {
		t.Fatalf("list = %+v %v", list, err)
	}
}
