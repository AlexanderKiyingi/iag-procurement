package repo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// (The warehouse names the stock pool, as it does in production since its
// stock_department change.)
//
// A restock request raised while the item had no using department, no price
// and no budget is filled in by a later scan once those exist, and left alone
// once someone has acted on it.
func TestLowStockScanRefreshesOpenRequests(t *testing.T) {
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	sku := "LSR-" + strings.ToUpper(uuid.NewString()[:6])
	if _, err := p.CreateItem(ctx, sku, "Seals", "Spares", "pcs", 0, 0, 0, "UGX", "", nil, "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	report := func(dept string) LowStock {
		return ParseLowStock(map[string]any{"sku": sku, "name": "Seals", "uom": "pcs", "qty": 2.0, "min_qty": 10.0, "department": dept, "stock_department": ""})
	}

	// First scan: no department, no price, no budget.
	r, created, err := p.RaiseLowStockRequisition(ctx, report(""), "", "evt-a", now)
	if err != nil || !created {
		t.Fatalf("raise: %v %v", created, err)
	}
	if r.Dept != "" || r.Total != 0 || r.BudgetID != "" {
		t.Fatalf("first raise: dept=%q total=%v budget=%q", r.Dept, r.Total, r.BudgetID)
	}

	// The item gets a price and the department a budget; the next scan names
	// the department.
	if _, err := p.pool.Exec(ctx, `UPDATE items SET last_price = 1500 WHERE sku = $1`, sku); err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, report(dept), "", "evt-b", now.Add(time.Hour)); err != nil || created {
		t.Fatalf("second scan must not raise another: created=%v err=%v", created, err)
	}
	var gotDept, gotBudget string
	var gotTotal float64
	read := func() {
		t.Helper()
		if err := p.pool.QueryRow(ctx, `SELECT COALESCE(dept,''), COALESCE(budget_id::text,''), total::float8 FROM requisitions WHERE id::text = $1`, r.ID).
			Scan(&gotDept, &gotBudget, &gotTotal); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if gotDept != dept || gotBudget != b.ID || gotTotal != 8*1500 {
		t.Fatalf("after refresh: dept=%q budget=%q total=%v, want %q %q %v", gotDept, gotBudget, gotTotal, dept, b.ID, 8*1500.0)
	}

	// Once signed, a later scan changes nothing.
	if _, err := p.pool.Exec(ctx, `UPDATE items SET last_price = 9999 WHERE sku = $1`, sku); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE requisition_lines SET est_unit_price = 0 WHERE requisition_id::text = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO requisition_approvals (requisition_id, tier, actor, decision, note) VALUES ($1, 1, 'x@t.test', 'approved', '')`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.RaiseLowStockRequisition(context.Background(), report(dept), "", "evt-c", now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	read()
	if gotTotal != 8*1500 {
		t.Fatalf("a signed request was re-priced: total=%v", gotTotal)
	}
}

// (An older warehouse that does not name the stock pool: restocks are keyed on
// SKU and charged department.)
//
// Naming a using department for an item whose restock request was raised
// without one fills that request in; it does not raise a second request for
// the same shortage. Production raised 13 such pairs on 25 Dec 2026.
func TestLowStockDepartmentNamedLaterRaisesNoDuplicate(t *testing.T) {
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	sku := "LSD-" + strings.ToUpper(uuid.NewString()[:6])
	if _, err := p.CreateItem(ctx, sku, "Nails", "Hardware", "kg", 0, 0, 0, "UGX", "", nil, "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	report := func(dept string) LowStock {
		return ParseLowStock(map[string]any{"sku": sku, "name": "Nails", "uom": "kg", "qty": 1.0, "min_qty": 5.0, "department": dept})
	}
	if report("").HasStockDepartment {
		t.Fatal("test needs a report without stock_department")
	}

	r, created, err := p.RaiseLowStockRequisition(ctx, report(""), "", "evt-a", now)
	if err != nil || !created {
		t.Fatalf("raise: %v %v", created, err)
	}

	if _, created, err := p.RaiseLowStockRequisition(ctx, report(dept), "", "evt-b", now.Add(time.Hour)); err != nil || created {
		t.Fatalf("department named later must not raise another: created=%v err=%v", created, err)
	}
	var n int
	var gotDept string
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM requisitions WHERE origin_system = $1 AND origin_ref LIKE $2`, OriginWarehouse, "lowstock:"+sku+":%").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := p.pool.QueryRow(ctx, `SELECT COALESCE(dept,'') FROM requisitions WHERE id::text = $1`, r.ID).Scan(&gotDept); err != nil {
		t.Fatal(err)
	}
	if n != 1 || gotDept != dept {
		t.Fatalf("requests=%d dept=%q, want 1 request charged to %q", n, gotDept, dept)
	}

	// Once that request is closed, the department's own restock is raised.
	if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET status = 'rejected' WHERE id::text = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, report(dept), "", "evt-c", now.Add(2*time.Hour)); err != nil || !created {
		t.Fatalf("after the old request closed: created=%v err=%v", created, err)
	}

	// A different department still gets its own request (keyed per department).
	other := uniqueDept()
	if _, created, err := p.RaiseLowStockRequisition(ctx, report(other), "", "evt-d", now.Add(3*time.Hour)); err != nil || !created {
		t.Fatalf("another department: created=%v err=%v", created, err)
	}
}
