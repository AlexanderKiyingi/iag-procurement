package repo

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
	appmigrations "iag-procurement/backend/migrations"
)

// Migration 077 removes one cancelled test order and nothing else, after which
// the service can delete the budget, requisition and RFQ it was holding.
// Requires TEST_DATABASE_URL.
func TestRemoveTestOrderMigration(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the test order removal test")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	sql, err := appmigrations.Files.ReadFile("077_remove_test_order.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	const testID = "eec25a8a-d01b-4654-b373-aeda1c6768a0"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	exists := func(id string) bool { return count(`SELECT count(*) FROM purchase_orders WHERE id = $1`, id) == 1 }

	p := NewProcurement(pool)
	b, err := p.CreateBudget(ctx, "T77-"+uuid.NewString(), "FYTEST", 1_000_000, "Ops", "t77")
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	pr, err := p.CreateRequisition(ctx, "T77", "Ops", "t77", "Medium", "", nil, 100, "UGX", b.ID, "", "t77")
	if err != nil {
		t.Fatalf("requisition: %v", err)
	}
	vendor, rfq, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO vendors (id, code, name) VALUES ($1, $2, 'T77 vendor')`, vendor, "T77-"+vendor[:8])
	exec(`INSERT INTO rfqs (id, title, status, requisition_id) VALUES ($1, 'T77', 'Cancelled', $2)`, rfq, pr.ID)
	// A database left over from an earlier run may still hold the row or number.
	exec(`DELETE FROM purchase_orders WHERE id = $1`, testID)
	exec(`UPDATE purchase_orders SET doc_no = NULL WHERE doc_no = 'PO-2026-0001'`)
	add := func(id, docNo, status string) {
		exec(`INSERT INTO purchase_orders (id, doc_no, title, vendor_id, total, status, budget_id, requisition_id, issued_vendor_id)
			VALUES ($1, $2, 'QAQM7FH RFQ cleaning', $3, 9500, $4, $5, $6, $3)`, id, docNo, vendor, status, b.ID, pr.ID)
		exec(`INSERT INTO purchase_order_issues (po_id, revision, vendor_id, document) VALUES ($1, 1, $2, '{}')`, id, vendor)
	}
	add(testID, "PO-2026-0001", "Approved")
	add(other, "T77-"+other[:8], "Cancelled")

	exec(string(sql))
	if !exists(testID) {
		t.Fatal("removed an order that was not cancelled")
	}

	exec(`UPDATE purchase_orders SET status = 'Cancelled' WHERE id = $1`, testID)
	grn := uuid.NewString()
	exec(`INSERT INTO grns (id, po_id, vendor_id) VALUES ($1, $2, $3)`, grn, testID, vendor)
	exec(string(sql))
	if !exists(testID) {
		t.Fatal("removed an order with goods received against it")
	}
	exec(`DELETE FROM grns WHERE id = $1`, grn)

	if err := p.DeletePurchaseOrder(ctx, testID, "t77"); !errors.Is(err, ErrConflict) {
		t.Fatalf("the service should refuse an issued order, got %v", err)
	}
	if err := p.DeleteBudget(ctx, b.ID, "t77"); err == nil {
		t.Fatal("budget deleted while orders still point to it")
	}

	exec(string(sql))
	exec(string(sql)) // a second run changes nothing
	if exists(testID) || count(`SELECT count(*) FROM purchase_order_issues WHERE po_id = $1`, testID) != 0 {
		t.Fatal("the test order or its issued copy is still there")
	}
	if !exists(other) || count(`SELECT count(*) FROM purchase_order_issues WHERE po_id = $1`, other) != 1 {
		t.Fatal("another order was touched")
	}

	exec(`UPDATE purchase_orders SET issued_vendor_id = NULL WHERE id = $1`, other)
	if err := p.DeletePurchaseOrder(ctx, other, "t77"); err != nil {
		t.Fatalf("delete unissued order: %v", err)
	}
	if err := p.DeleteRfq(ctx, rfq, "t77"); err != nil {
		t.Fatalf("delete rfq: %v", err)
	}
	if err := p.DeleteRequisition(ctx, pr.ID, "t77"); err != nil {
		t.Fatalf("delete requisition: %v", err)
	}
	if err := p.DeleteBudget(ctx, b.ID, "t77"); err != nil {
		t.Fatalf("delete budget: %v", err)
	}
	if err := p.DeleteVendor(ctx, vendor, "t77"); err != nil {
		t.Fatalf("delete vendor: %v", err)
	}
}
