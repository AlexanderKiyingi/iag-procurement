package repo

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Database-backed coverage for migration 047 (supplier self-service).
// Requires TEST_DATABASE_URL.

func TestSupplierSelfServiceLifecycle(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(1_000_000_000)
	vendor, err := p.CreateVendor(ctx, "Supplier "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "NET30", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	other, err := p.CreateVendor(ctx, "Other "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "NET30", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	item, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Jute bag", "Packaging", "pc", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	stray, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Not ordered", "Packaging", "pc", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	budget, err := p.CreateBudget(ctx, "SP-"+uuid.NewString(), "FYTEST", 1_000_000, uniqueDept(), "t")
	if err != nil {
		t.Fatal(err)
	}
	po, err := p.CreatePurchaseOrder(ctx, vendor.ID, "Bags", "UGX", budget.ID, "", nil,
		[]models.PoLine{{ItemID: item.ID, Qty: 10, Price: 5}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}

	// Acknowledgement: own orders only, a decline needs a reason, the answer is final.
	if _, err := p.AcknowledgePO(ctx, other.ID, po.ID, true, "", "s@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other vendor ack: %v", err)
	}
	if _, err := p.AcknowledgePO(ctx, vendor.ID, po.ID, false, " ", "s@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("decline without reason: %v", err)
	}
	acked, err := p.AcknowledgePO(ctx, vendor.ID, po.ID, true, "ships Monday", "s@x")
	if err != nil {
		t.Fatal(err)
	}
	if acked.AckStatus != AckAccepted || acked.AckNote != "ships Monday" || acked.AckAt == "" {
		t.Fatalf("ack echo = %q %q %q", acked.AckStatus, acked.AckNote, acked.AckAt)
	}
	if _, err := p.AcknowledgePO(ctx, vendor.ID, po.ID, true, "", "s@x"); err != nil {
		t.Fatalf("same answer again: %v", err)
	}
	if _, err := p.AcknowledgePO(ctx, vendor.ID, po.ID, false, "changed mind", "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changing the answer: %v", err)
	}

	// Delivery notes: items on the order, within what is open (in transit counts).
	dnLines := func(id string, q float64) DeliveryNoteInput {
		return DeliveryNoteInput{SupplierRef: "DN-77", Carrier: "Truck", Lines: []DeliveryNoteLineInput{{ItemID: id, Qty: q}}}
	}
	if _, err := p.SubmitDeliveryNote(ctx, vendor.ID, po.ID, dnLines(stray.ID, 1), "s@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("item not on order: %v", err)
	}
	if _, err := p.SubmitDeliveryNote(ctx, vendor.ID, po.ID, dnLines(item.ID, 11), "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("over-ship: %v", err)
	}
	if _, err := p.SubmitDeliveryNote(ctx, other.ID, po.ID, dnLines(item.ID, 1), "s@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other vendor ship: %v", err)
	}
	dn, err := p.SubmitDeliveryNote(ctx, vendor.ID, po.ID, dnLines(item.ID, 6), "s@x")
	if err != nil {
		t.Fatal(err)
	}
	if dn.Status != DeliveryNoteSubmitted || len(dn.Lines) != 1 || dn.Lines[0].Qty != 6 || dn.Lines[0].ItemName != "Jute bag" || dn.SupplierRef != "DN-77" {
		t.Fatalf("delivery note echo = %+v", dn)
	}
	if _, err := p.SubmitDeliveryNote(ctx, vendor.ID, po.ID, dnLines(item.ID, 5), "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("in-transit counts against what is open: %v", err)
	}
	spare, err := p.SubmitDeliveryNote(ctx, vendor.ID, po.ID, dnLines(item.ID, 4), "s@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.WithdrawDeliveryNote(ctx, other.ID, spare.ID, "o@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other vendor withdraw: %v", err)
	}
	if w, err := p.WithdrawDeliveryNote(ctx, vendor.ID, spare.ID, "s@x"); err != nil || w.Status != DeliveryNoteWithdrawn {
		t.Fatalf("withdraw: %v %+v", err, w)
	}
	if _, err := p.WithdrawDeliveryNote(ctx, vendor.ID, spare.ID, "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdraw twice: %v", err)
	}
	notes, err := p.ListDeliveryNotes(ctx, DeliveryNoteFilter{VendorID: vendor.ID})
	if err != nil || len(notes) != 2 {
		t.Fatalf("list by vendor: %v, %d", err, len(notes))
	}
	if notes, err := p.ListDeliveryNotes(ctx, DeliveryNoteFilter{VendorID: other.ID}); err != nil || len(notes) != 0 {
		t.Fatalf("list other vendor: %v, %d", err, len(notes))
	}

	// A receipt raised from the note takes its lines at the order's price
	// and marks it received; the note cannot be received twice.
	grn, err := p.CreateGrn(ctx, vendor.ID, &po.ID, "store", "Posted", nil, nil, false, "", "Main", "", "store@x",
		GrnExtras{DeliveryNoteID: dn.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(grn.Lines) != 1 || grn.Lines[0].Qty != 6 || grn.Lines[0].UnitPrice != 5 {
		t.Fatalf("receipt lines from note = %+v", grn.Lines)
	}
	got, err := p.getDeliveryNote(ctx, dn.ID)
	if err != nil || got.Status != DeliveryNoteReceived || got.GrnID == nil || *got.GrnID != grn.ID {
		t.Fatalf("note after receipt: %v %+v", err, got)
	}
	if _, err := p.CreateGrn(ctx, vendor.ID, &po.ID, "store", "Draft", nil, nil, false, "", "Main", "", "store@x",
		GrnExtras{DeliveryNoteID: dn.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("receive twice: %v", err)
	}

	// Supplier invoices: currency is the order's, capped at the order total.
	if _, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-1", Amount: 60}, "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("over the order total: %v", err)
	}
	if _, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-1", Amount: 30, Currency: "USD"}, "s@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("currency mismatch: %v", err)
	}
	if _, err := p.SubmitSupplierInvoice(ctx, other.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-1", Amount: 30}, "o@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other vendor invoice: %v", err)
	}
	inv, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-1", Amount: 30, Note: "first delivery"}, "s@x")
	if err != nil {
		t.Fatal(err)
	}
	if inv.Status != SupplierSubmittedStatus || inv.SubmittedVia != "portal" || inv.SupplierNote != "first delivery" || inv.Currency != "UGX" {
		t.Fatalf("invoice echo = %+v", inv)
	}
	if _, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "s-1", Amount: 5}, "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate invoice number: %v", err)
	}
	if _, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-2", Amount: 25}, "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("open invoices count against the total: %v", err)
	}
	// Outside the approval flow until a buyer accepts it.
	if _, err := p.ApproveInvoice(ctx, inv.ID, "ap@x", holdsAll); !errors.Is(err, ErrConflict) {
		t.Fatalf("approve before accept: %v", err)
	}
	amt := 1.0
	if _, err := p.UpdateInvoice(ctx, inv.ID, nil, nil, nil, &amt, nil, nil, nil, nil, nil, nil, InvoiceTaxPatch{}, "ap@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("patch before accept: %v", err)
	}
	accepted, err := p.AcceptSupplierInvoice(ctx, inv.ID, "ok", "ap@x")
	if err != nil || accepted.Status != "Pending Approval" || accepted.ReviewNote != "ok" {
		t.Fatalf("accept: %v %+v", err, accepted)
	}
	if _, err := p.AcceptSupplierInvoice(ctx, inv.ID, "", "ap@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("accept twice: %v", err)
	}
	sub := SupplierSubmittedStatus
	if _, err := p.UpdateInvoice(ctx, inv.ID, nil, nil, nil, nil, nil, &sub, nil, nil, nil, nil, InvoiceTaxPatch{}, "ap@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("patch into supplier status: %v", err)
	}

	second, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-2", Amount: 20}, "s@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.RejectSupplierInvoice(ctx, second.ID, "", "ap@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("reject without reason: %v", err)
	}
	rejected, err := p.RejectSupplierInvoice(ctx, second.ID, "wrong bank details", "ap@x")
	if err != nil || rejected.Status != "Rejected" || rejected.ReviewNote != "wrong bank details" {
		t.Fatalf("reject: %v %+v", err, rejected)
	}
	// A rejected invoice frees its claim and its number.
	if _, err := p.SubmitSupplierInvoice(ctx, vendor.ID, SupplierInvoiceInput{PoID: po.ID, InvoiceNo: "S-2", Amount: 20}, "s@x"); err != nil {
		t.Fatalf("resubmit after reject: %v", err)
	}

	// Portal lists: paged, with acknowledgement, lines, transit and review notes.
	pos, err := p.ListPortalPOs(ctx, vendor.ID, PortalPage{Limit: 10})
	if err != nil || len(pos) != 1 {
		t.Fatalf("portal POs: %v %d", err, len(pos))
	}
	if pos[0].AckStatus != AckAccepted || pos[0].Invoiced != 50 || len(pos[0].Lines) != 1 ||
		pos[0].Lines[0].ReceivedQty != 6 || pos[0].Lines[0].InTransit != 0 {
		t.Fatalf("portal PO = %+v", pos[0])
	}
	invs, err := p.ListPortalInvoices(ctx, vendor.ID, PortalPage{Limit: 1})
	if err != nil || len(invs) != 2 { // limit+1 for hasMore
		t.Fatalf("portal invoices page: %v %d", err, len(invs))
	}
	all, err := p.ListPortalInvoices(ctx, vendor.ID, PortalPage{})
	if err != nil || len(all) != 3 {
		t.Fatalf("portal invoices: %v %d", err, len(all))
	}
	var sawReason bool
	for _, i := range all {
		if i.ReviewNote == "wrong bank details" && i.Status == "Rejected" {
			sawReason = true
		}
		if i.PaymentStatus != "" {
			t.Fatalf("unbooked invoice has payment status %q", i.PaymentStatus)
		}
	}
	if !sawReason {
		t.Fatal("rejection reason not on the portal list")
	}

	// Attachment ownership.
	if ok, err := p.PortalOwnsRecord(ctx, vendor.ID, "invoice", inv.ID); err != nil || !ok {
		t.Fatalf("own invoice: %v %v", ok, err)
	}
	if ok, err := p.PortalOwnsRecord(ctx, other.ID, "invoice", inv.ID); err != nil || ok {
		t.Fatalf("other's invoice: %v %v", ok, err)
	}
	if ok, err := p.PortalOwnsRecord(ctx, vendor.ID, "delivery_note", dn.ID); err != nil || !ok {
		t.Fatalf("own delivery note: %v %v", ok, err)
	}
	if _, err := p.PortalOwnsRecord(ctx, vendor.ID, "purchase_order", po.ID); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unsupported kind: %v", err)
	}

}

func TestDeletingAReceiptReopensItsDeliveryNote(t *testing.T) {
	p, ctx := testProcurement(t)
	vendorID, itemID, _, poID := receivingFixture(t, p, ctx, 100)
	dn, err := p.SubmitDeliveryNote(ctx, vendorID, poID, DeliveryNoteInput{Lines: []DeliveryNoteLineInput{{ItemID: itemID, Qty: 1}}}, "s@x")
	if err != nil {
		t.Fatal(err)
	}
	grn, err := p.CreateGrn(ctx, vendorID, &poID, "store", "Draft", nil, nil, false, "", "Main", "", "store@x", GrnExtras{DeliveryNoteID: dn.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteGrn(ctx, grn.ID, "store@x"); err != nil {
		t.Fatal(err)
	}
	if got, err := p.getDeliveryNote(ctx, dn.ID); err != nil || got.Status != DeliveryNoteSubmitted || got.GrnID != nil {
		t.Fatalf("note after receipt delete: %v %+v", err, got)
	}
}

func TestSupplierDeclineBlocksShippingAndInvoicing(t *testing.T) {
	p, ctx := testProcurement(t)
	vendorID, itemID, _, poID := receivingFixture(t, p, ctx, 100)
	if _, err := p.AcknowledgePO(ctx, vendorID, poID, false, "cannot meet the date", "s@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SubmitDeliveryNote(ctx, vendorID, poID, DeliveryNoteInput{Lines: []DeliveryNoteLineInput{{ItemID: itemID, Qty: 1}}}, "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ship a declined order: %v", err)
	}
	if _, err := p.SubmitSupplierInvoice(ctx, vendorID, SupplierInvoiceInput{PoID: poID, InvoiceNo: "D-1", Amount: 10}, "s@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("invoice a declined order: %v", err)
	}
}

func TestNoBidQuoteLines(t *testing.T) {
	p, ctx := testProcurement(t)
	f := tenderSetup(t, p, ctx, 1)
	unsealed := false
	rfq, err := p.CreateRfq(ctx, RfqInput{Title: "No-bid " + uuid.NewString(), RequisitionID: f.reqID, Invited: f.vendors, Sealed: &unsealed,
		Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 10}, {ItemID: f.items[1], Qty: 2}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	l0, l1 := rfq.Lines[0].ID, rfq.Lines[1].ID
	if _, err := p.SubmitVendorQuote(ctx, f.vendors[0], rfq.ID, QuoteInput{Currency: "UGX", Lines: []QuoteLineInput{
		{RfqLineID: l0, NoBid: true}, {RfqLineID: l1, NoBid: true}}}, "s@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("all lines no-bid: %v", err)
	}
	if _, err := p.SubmitVendorQuote(ctx, f.vendors[0], rfq.ID, QuoteInput{Currency: "UGX", Lines: []QuoteLineInput{
		{RfqLineID: l0, UnitPrice: 3}, {RfqLineID: l1, NoBid: true, UnitPrice: 9}}}, "s@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("priced no-bid: %v", err)
	}
	if _, err := p.SubmitVendorQuote(ctx, f.vendors[0], rfq.ID, QuoteInput{Currency: "UGX", Lines: []QuoteLineInput{
		{RfqLineID: l0, UnitPrice: 3}, {RfqLineID: l1, NoBid: true}}}, "s@x"); err != nil {
		t.Fatal(err)
	}
	quotes, err := p.ListRfqQuotes(ctx, rfq.ID)
	if err != nil || len(quotes) != 1 {
		t.Fatalf("quotes: %v %d", err, len(quotes))
	}
	q := quotes[0]
	if q.Amount == nil || *q.Amount != 30 {
		t.Fatalf("amount = %v, want 30 (no-bid line left out)", q.Amount)
	}
	var bid, noBid int
	for _, l := range q.Lines {
		if l.NoBid {
			noBid++
			if l.UnitPrice != nil || l.Qty != 0 {
				t.Fatalf("no-bid line carries a price: %+v", l)
			}
		} else {
			bid++
		}
	}
	if bid != 1 || noBid != 1 {
		t.Fatalf("lines: bid=%d noBid=%d", bid, noBid)
	}
	ev, err := p.EvaluateRfq(ctx, rfq.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, el := range ev.Lines {
		if el.RfqLineID == l1 && len(el.Offers) != 0 {
			t.Fatalf("no-bid line has offers: %+v", el.Offers)
		}
	}
}

// A supplier sees an order from its approval on, and no unsettled changes to it.
func TestPortalShowsOnlyIssuedOrders(t *testing.T) {
	p, ctx := testProcurement(t)
	newVendor := func() string {
		v, err := p.CreateVendor(ctx, "Supplier "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "", 0, "Active", "t")
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	first, second := newVendor(), newVendor()
	item, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Jute bag", "Packaging", "pc", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	budget, err := p.CreateBudget(ctx, "PV-"+uuid.NewString(), "FYTEST", 10_000_000, uniqueDept(), "t")
	if err != nil {
		t.Fatal(err)
	}
	lines := func(qty float64) []models.PoLine { return []models.PoLine{{ItemID: item.ID, Qty: qty, Price: 5}} }
	seen := func(step, vendorID, status string) PortalPO {
		t.Helper()
		pos, err := p.ListPortalPOs(ctx, vendorID, PortalPage{})
		if err != nil {
			t.Fatal(err)
		}
		if status == "" {
			if len(pos) != 0 {
				t.Fatalf("%s: supplier sees %+v", step, pos)
			}
			return PortalPO{}
		}
		if len(pos) != 1 || pos[0].Status != status {
			t.Fatalf("%s: want one order %q, got %+v", step, status, pos)
		}
		return pos[0]
	}
	approve := func(id string) {
		t.Helper()
		if _, _, err := p.ApprovePurchaseOrder(ctx, id, "boss-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
			t.Fatal(err)
		}
	}

	po, err := p.CreatePurchaseOrder(ctx, first, "Bags", "UGX", budget.ID, "", nil, lines(10), "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if po.Status != "Pending Approval" {
		t.Fatalf("status = %s", po.Status)
	}
	seen("waiting for approval", first, "")
	approve(po.ID)
	if o := seen("approved", first, "Approved"); o.Total != 50 || len(o.Lines) != 1 {
		t.Fatalf("approved order = %+v", o)
	}

	more := lines(20)
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, nil, nil, nil, &more, nil, "buyer"); err != nil {
		t.Fatal(err)
	}
	if o := seen("sent back for approval", first, PortalBeingChanged); o.Total != 0 || o.Title != "" || len(o.Lines) != 0 || o.DocNo == "" {
		t.Fatalf("a change being approved gave away %+v", o)
	}
	approve(po.ID)
	if o := seen("approved again", first, "Approved"); o.Total != 100 {
		t.Fatalf("total = %v", o.Total)
	}

	// Moved to another supplier: neither sees it until that is approved.
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, &second, nil, nil, nil, nil, nil, nil, nil, "buyer"); err != nil {
		t.Fatal(err)
	}
	seen("moved, old supplier", first, "")
	seen("moved, new supplier, not approved", second, "")
	approve(po.ID)
	seen("moved and approved", second, "Approved")

	cancelled := "Cancelled"
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "buyer"); err != nil {
		t.Fatal(err)
	}
	seen("cancelled after it was issued", second, "Cancelled")
	never, err := p.CreatePurchaseOrder(ctx, first, "Never sent", "UGX", budget.ID, "", nil, lines(1), "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdatePurchaseOrder(ctx, never.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "buyer"); err != nil {
		t.Fatal(err)
	}
	seen("cancelled before it was issued", first, "")
}
