package repo

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// The person who entered an invoice, or accepted a supplier's, cannot approve
// it. Requires TEST_DATABASE_URL.
func TestInvoiceNeedsASecondPerson(t *testing.T) {
	p, ctx := testProcurement(t)
	received := func() p3Fixture {
		t.Helper()
		f := p3PO(t, p, ctx, [2]float64{1, 50})
		if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 1}); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := received()
	inv, err := p.CreateInvoice(ctx, f.vendorID, &f.poID, 50, "UGX", nil, nil, "", nil, InvoiceTax{}, "Clerk@x")
	if err != nil || inv.EnteredBy != "Clerk@x" {
		t.Fatalf("%+v %v", inv, err)
	}
	if _, err := p.ApproveInvoice(ctx, inv.ID, " clerk@X", holdsAll); !errors.Is(err, ErrForbidden) {
		t.Fatalf("own invoice: %v", err)
	}
	if _, err := p.ApproveInvoice(ctx, inv.ID, "boss@x", holdsAll); err != nil {
		t.Fatal(err)
	}

	f = received()
	sub, err := p.SubmitSupplierInvoice(ctx, f.vendorID, SupplierInvoiceInput{PoID: f.poID, InvoiceNo: "S-" + uuid.NewString(), Amount: 50}, "s@x")
	if err != nil || sub.EnteredBy != "" {
		t.Fatalf("%+v %v", sub, err)
	}
	if acc, err := p.AcceptSupplierInvoice(ctx, sub.ID, "", "buyer@x"); err != nil || acc.EnteredBy != "buyer@x" {
		t.Fatalf("%+v %v", acc, err)
	}
	if _, err := p.ApproveInvoice(ctx, sub.ID, "buyer@x", holdsAll); !errors.Is(err, ErrForbidden) {
		t.Fatalf("accepted it: %v", err)
	}
	if _, err := p.ApproveInvoice(ctx, sub.ID, "boss@x", holdsAll); err != nil {
		t.Fatal(err)
	}
}

func TestInvoiceEnteredByBackfill(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{1, 50})
	sql, err := os.ReadFile("../../migrations/058_invoice_entered_by.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ user, via, want string }{
		{"clerk@x", "buyer", "clerk@x"}, {"unknown", "buyer", ""}, {"s@x", "portal", ""}, {"", "buyer", ""},
	} {
		var id string
		if err := p.pool.QueryRow(ctx, `INSERT INTO invoices (invoice_no, vendor_id, amount, status, submitted_via)
			VALUES ($1, $2, 5, 'Pending Approval', $3) RETURNING id::text`, uuid.NewString(), f.vendorID, c.via).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO audit_entries (username, action, target) VALUES ($1, 'create', $2), ('later@x', 'update', $2)`, c.user, id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := p.pool.QueryRow(ctx, `SELECT created_by FROM invoices WHERE id::text = $1`, id).Scan(&got); err != nil || strings.TrimSpace(got) != c.want {
			t.Errorf("%+v: created_by = %q %v", c, got, err)
		}
	}
}
