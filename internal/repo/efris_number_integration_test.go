package repo

import (
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// The supplier's EFRIS number is stored on the invoice, can be corrected until
// approval, and goes to finance on approval. Requires TEST_DATABASE_URL.
func TestInvoiceEfrisNumber(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{1, 100})
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 1}); err != nil {
		t.Fatal(err)
	}
	no := "E-" + uuid.NewString()
	inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 118, "UGX", nil, &no, "", nil,
		InvoiceTax{VatAmount: 18, EfrisNumber: "  1234567890  "}, "clerk@x")
	if err != nil || inv.EfrisNumber != "1234567890" {
		t.Fatalf("%+v %v", inv, err)
	}
	fix := "9999"
	if _, err := p.UpdateInvoice(ctx, inv.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, InvoiceTaxPatch{EfrisNumber: &fix}, "clerk@x"); err != nil {
		t.Fatal(err)
	}
	got, err := p.GetInvoice(ctx, inv.ID)
	if err != nil || got.EfrisNumber != "9999" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := p.ApproveInvoice(ctx, inv.ID, "boss@x", holdsAll); err != nil {
		t.Fatal(err)
	}
	ev := outboxPayloads(t, p, ctx, "procurement.invoice.received", no)
	if len(ev) != 1 || ev[0]["efrisNumber"] != "9999" {
		t.Fatalf("event = %v", ev)
	}

	// Without a number the field is left out, so an older finance sees no change.
	no2 := "E-" + uuid.NewString()
	f2 := p3PO(t, p, ctx, [2]float64{1, 50})
	if _, err := receive(p, ctx, f2, "Posted", models.GrnLine{ItemID: f2.items[0], Qty: 1}); err != nil {
		t.Fatal(err)
	}
	inv2, err := p.CreateInvoice(ctx, f2.vendorID, &f2.poID, 50, "UGX", nil, &no2, "", nil, InvoiceTax{}, "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApproveInvoice(ctx, inv2.ID, "boss@x", holdsAll); err != nil {
		t.Fatal(err)
	}
	if ev := outboxPayloads(t, p, ctx, "procurement.invoice.received", no2); len(ev) != 1 || ev[0]["efrisNumber"] != nil {
		t.Fatalf("event = %v", ev)
	}

	// The supplier's portal form carries it too.
	f3 := p3PO(t, p, ctx, [2]float64{1, 50})
	sub, err := p.SubmitSupplierInvoice(ctx, f3.vendorID, SupplierInvoiceInput{PoID: f3.poID, InvoiceNo: "S-" + uuid.NewString(), Amount: 50, EfrisNumber: "555"}, "s@x")
	if err != nil || sub.EfrisNumber != "555" {
		t.Fatalf("%+v %v", sub, err)
	}
}
