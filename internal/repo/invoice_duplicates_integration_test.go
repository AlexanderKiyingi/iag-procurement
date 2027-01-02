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

// One supplier invoice number, one record. Requires TEST_DATABASE_URL.
func TestSupplierInvoiceNumberIsUsedOnce(t *testing.T) {
	p, ctx := testProcurement(t)
	f, other := p3PO(t, p, ctx, [2]float64{1, 50}), p3PO(t, p, ctx, [2]float64{1, 50})
	add := func(vendor, no string, amount float64) (*models.Invoice, error) {
		return p.CreateInvoice(ctx, vendor, nil, amount, "UGX", nil, &no, "", nil, InvoiceTax{}, "ap")
	}
	no := "INV-" + uuid.NewString()[:8]
	first, err := add(f.vendorID, no, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, same := range []string{no, strings.ToLower(no), " " + strings.ReplaceAll(no, "-", " / ") + " "} {
		if _, err := add(f.vendorID, same, 70); !errors.Is(err, ErrConflict) {
			t.Errorf("%q: %v", same, err)
		}
	}
	if _, err := add(other.vendorID, no, 50); err != nil {
		t.Fatalf("another supplier's own number: %v", err)
	}
	// Two invoices with no number given never collide.
	for range 2 {
		if _, err := p.CreateInvoice(ctx, f.vendorID, nil, 5, "UGX", nil, nil, "", nil, InvoiceTax{}, "ap"); err != nil {
			t.Fatal(err)
		}
	}

	// Same amount and day under another number: saved, with a warning.
	second, err := add(f.vendorID, no+"B", 50)
	if err != nil || len(second.PossibleDuplicateOf) != 1 || second.PossibleDuplicateOf[0] != no {
		t.Fatalf("possible duplicate = %+v %v", second, err)
	}
	patch := func(id string, number, status *string, amount *float64) (*models.Invoice, error) {
		return p.UpdateInvoice(ctx, id, number, nil, nil, amount, nil, status, nil, nil, nil, nil, InvoiceTaxPatch{}, "ap")
	}
	if _, err := patch(second.ID, &no, nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("edit onto a used number: %v", err)
	}
	amt := 60.0
	if inv, err := patch(second.ID, nil, nil, &amt); err != nil || len(inv.PossibleDuplicateOf) != 0 {
		t.Fatalf("ordinary edit: %+v %v", inv, err)
	}

	// A rejected invoice frees its number, and cannot be reopened onto it.
	rejected, pending := "Rejected", "Pending Approval"
	if _, err := patch(first.ID, nil, &rejected, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := add(f.vendorID, no, 50); err != nil {
		t.Fatalf("after reject: %v", err)
	}
	if _, err := patch(first.ID, nil, &pending, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("reopen: %v", err)
	}
}

func TestOldDuplicateCannotBeApprovedTwice(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 50})
	if _, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 2, UnitPrice: 50}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	// Two copies from before the check, written straight to the table.
	var ids [2]string
	no := "OLD-" + uuid.NewString()[:8]
	for i := range ids {
		if err := p.pool.QueryRow(ctx, `INSERT INTO invoices (invoice_no, vendor_id, po_id, amount, currency, status, invoice_date)
			VALUES ($1, $2, $3, 100, 'UGX', 'Pending Approval', CURRENT_DATE) RETURNING id::text`, no, f.vendorID, f.poID).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.ApproveInvoice(ctx, ids[0], "boss", holdsAll); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApproveInvoice(ctx, ids[1], "boss", holdsAll); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "reject this copy") {
		t.Fatalf("second copy: %v", err)
	}
	// The report for production finds them.
	sql, err := os.ReadFile("../../scripts/duplicate-invoices.sql")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := p.pool.Query(ctx, string(sql))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		v, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range v[1].([]any) {
			found = found || n == no
		}
	}
	if err := rows.Err(); err != nil || !found {
		t.Fatalf("report: found=%v err=%v", found, err)
	}
}

func TestConcurrentInvoiceEntryKeepsOne(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{1, 50})
	no := "RACE-" + uuid.NewString()
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = p.CreateInvoice(context.WithoutCancel(ctx), f.vendorID, nil, 50, "UGX", nil, &no, "", nil, InvoiceTax{}, "ap")
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrConflict) {
			t.Error(err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d copies saved, want 1", ok)
	}
}
