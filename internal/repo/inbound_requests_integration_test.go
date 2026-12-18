package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Database-backed coverage for the inbound requests plan: requests kept
// without a budget, lines on inbound requests, low-stock restock requisitions
// and the requester's own list. Requires TEST_DATABASE_URL.
func TestInboundRequests(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	t.Setenv("PROCUREMENT_DEFAULT_BUDGET_ID", "")

	// A department with no budget is kept, unbudgeted, not dropped.
	dept := "NB" + strings.ToUpper(uuid.NewString()[:6])
	if _, err := p.ResolveBudgetForDept(ctx, dept); !errors.Is(err, ErrNoBudget) {
		t.Fatalf("want no budget, got %v", err)
	}
	who := "asker-" + uuid.NewString()[:6] + "@iag.test"
	need := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	row, err := p.CreateInboundRequest(ctx, InboundRequest{
		OriginSystem: "hr", OriginRef: "req:" + who + ":1", Title: "Printer toner", Dept: dept,
		Requester: who, NeededBy: &need,
		Lines: []RequisitionLineInput{{Description: "Toner HP 26A", Qty: 3, UOM: "pcs", EstUnitPrice: 120_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "Pending Approval" || row.BudgetID != "" || row.Total != 360_000 || row.NeededBy != "2027-01-15" ||
		len(row.Lines) != 1 || row.Lines[0].Qty != 3 || row.OriginSystem != "hr" {
		t.Fatalf("row = %+v", row)
	}
	if _, err := p.CreateInboundRequest(ctx, InboundRequest{
		OriginSystem: "hr", OriginRef: "req:" + who + ":1", Title: "again", Dept: dept, Requester: who,
	}); !errors.Is(err, ErrProcurementRequestExists) {
		t.Fatalf("repeat: want exists, got %v", err)
	}
	// Approval refuses it until a budget is set.
	if _, _, err := p.ApproveRequisitionTier(ctx, row.ID, "approver@iag.test", func(string) bool { return true }, ""); err == nil {
		t.Fatal("approved a requisition with no budget")
	}

	mine, err := p.ListRequisitionsByRequester(ctx, strings.ToUpper(who), 50)
	if err != nil || len(mine) != 1 || mine[0].DocNo != row.DocNo || len(mine[0].Lines) != 1 {
		t.Fatalf("mine = %+v, %v", mine, err)
	}

	// Low stock: a restock requisition charged to the using department,
	// priced from procurement's catalogue, raised once while it is open.
	sku := "LS-" + strings.ToUpper(uuid.NewString()[:6])
	if _, err := p.CreateItem(ctx, sku, "Jute bags", "Packaging", "pcs", 0, 0, 2500, "UGX", "", nil, "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	ls := ParseLowStock(map[string]any{
		"sku": sku, "name": "Jute bags", "uom": "pcs", "bin_code": "A-01",
		"qty": 40.0, "min_qty": "100", "max_qty": 500.0, "department": dept,
	})
	r1, created, err := p.RaiseLowStockRequisition(ctx, ls, "", "evt-1", now)
	if err != nil || !created {
		t.Fatalf("raise: %v %v", created, err)
	}
	if r1.Dept != dept || r1.OriginSystem != OriginWarehouse || r1.Total != 460*2500 ||
		len(r1.Lines) != 1 || r1.Lines[0].Qty != 460 || r1.Lines[0].ItemID == "" || !strings.Contains(r1.Title, sku) {
		t.Fatalf("restock = %+v", r1)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ls, "", "evt-2", now.AddDate(0, 1, 0)); err != nil || created {
		t.Fatalf("second report while open: created=%v err=%v", created, err)
	}
	// Once closed, next month's report raises a new one.
	if _, err := pool.Exec(ctx, `UPDATE requisitions SET status = 'Closed' WHERE id = $1::uuid`, r1.ID); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ls, "", "evt-3", now); err != nil || created {
		t.Fatalf("same month after close: created=%v err=%v", created, err)
	}
	r2, created, err := p.RaiseLowStockRequisition(ctx, ls, "", "evt-4", now.AddDate(0, 1, 0))
	if err != nil || !created || r2.DocNo == r1.DocNo {
		t.Fatalf("next month: %+v %v %v", r2, created, err)
	}

	// No using department: the fallback is charged; nothing to buy: nothing raised.
	sku2 := "LS-" + strings.ToUpper(uuid.NewString()[:6])
	r3, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku2, Qty: 0, MinQty: 10}, "Stores", "evt-5", now)
	if err != nil || !created || r3.Dept != "Stores" || r3.Priority != "High" || r3.Lines[0].Qty != 10 || r3.Lines[0].ItemID != "" {
		t.Fatalf("fallback = %+v %v %v", r3, created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: "LS-NONE", Qty: 50, MinQty: 10}, "", "evt-6", now); err != nil || created {
		t.Fatalf("not low: created=%v err=%v", created, err)
	}

	// Restocks are per (SKU, department): two departments short of the same
	// SKU each get one; the same department (any case or spacing) gets one.
	sku3 := "LS-" + strings.ToUpper(uuid.NewString()[:6])
	deptA := "FLT" + strings.ToUpper(uuid.NewString()[:6])
	deptB := "MNT" + strings.ToUpper(uuid.NewString()[:6])
	short := func(dept string) LowStock { return LowStock{SKU: sku3, Qty: 2, MinQty: 10, Department: dept} }
	ra, created, err := p.RaiseLowStockRequisition(ctx, short(deptA), "Stores", "evt-7", now)
	if err != nil || !created || ra.Dept != deptA {
		t.Fatalf("dept A: %+v %v %v", ra, created, err)
	}
	rb, created, err := p.RaiseLowStockRequisition(ctx, short(deptB), "Stores", "evt-8", now)
	if err != nil || !created || rb.Dept != deptB || rb.DocNo == ra.DocNo {
		t.Fatalf("dept B, same SKU: %+v %v %v", rb, created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, short(" "+strings.ToLower(deptA)+" "), "Stores", "evt-9", now.AddDate(0, 1, 0)); err != nil || created {
		t.Fatalf("dept A again while open: created=%v err=%v", created, err)
	}
	// The fallback department is its own key too.
	rf, created, err := p.RaiseLowStockRequisition(ctx, short(""), "Stores", "evt-10", now)
	if err != nil || !created || rf.Dept != "Stores" {
		t.Fatalf("fallback dept, same SKU: %+v %v %v", rf, created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, short("stores"), "", "evt-11", now); err != nil || created {
		t.Fatalf("named dept equal to fallback while open: created=%v err=%v", created, err)
	}
	// Closed, deptA's monthly limit still holds; deptB's open one is untouched.
	if _, err := pool.Exec(ctx, `UPDATE requisitions SET status = 'Closed' WHERE id = $1::uuid`, ra.ID); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, short(deptA), "", "evt-12", now); err != nil || created {
		t.Fatalf("dept A same month after close: created=%v err=%v", created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, short(deptB), "", "evt-13", now.AddDate(0, 1, 0)); err != nil || created {
		t.Fatalf("dept B while open: created=%v err=%v", created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, short(deptA), "", "evt-14", now.AddDate(0, 1, 0)); err != nil || !created {
		t.Fatalf("dept A next month: created=%v err=%v", created, err)
	}

	// A restock raised before the per-department split (ref without the
	// department) still counts for its own department, and only for it.
	sku4 := "LS-" + strings.ToUpper(uuid.NewString()[:6])
	if _, err := p.CreateInboundRequest(ctx, InboundRequest{
		OriginSystem: OriginWarehouse, OriginRef: "lowstock:" + sku4 + ":" + now.Format("2006-01"),
		Title: "Restock " + sku4, Dept: deptA, Requester: "Warehouse low-stock check",
	}); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku4, Qty: 1, MinQty: 5, Department: deptA}, "", "evt-15", now); err != nil || created {
		t.Fatalf("legacy open restock, same dept: created=%v err=%v", created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku4, Qty: 1, MinQty: 5, Department: deptB}, "", "evt-16", now); err != nil || !created {
		t.Fatalf("legacy restock, other dept: created=%v err=%v", created, err)
	}

	// The warehouse names the stock pool: restocks are keyed on (SKU, pool),
	// and a change in the charged department raises no second one.
	sku5 := "LS:" + strings.ToUpper(uuid.NewString()[:6]) // ":" in a SKU is escaped
	deptC := "PRD" + strings.ToUpper(uuid.NewString()[:6])
	pooled := func(pool, charged string) LowStock {
		return LowStock{SKU: sku5, Qty: 2, MinQty: 10, Department: charged, StockDepartment: pool, HasStockDepartment: true}
	}
	rp, created, err := p.RaiseLowStockRequisition(ctx, pooled("Fleet", deptA), "", "evt-17", now)
	if err != nil || !created || rp.Dept != deptA || rp.OriginRef != lowStockPoolRefPrefix(sku5, "Fleet")+"2026-12" {
		t.Fatalf("pool raise: %+v %v %v", rp, created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, pooled(" fleet ", deptB), "", "evt-18", now); err != nil || created {
		t.Fatalf("same pool, charged dept drifted: created=%v err=%v", created, err)
	}
	rg, created, err := p.RaiseLowStockRequisition(ctx, pooled("", deptA), "", "evt-19", now)
	if err != nil || !created || rg.OriginRef != lowStockPoolRefPrefix(sku5, "")+"2026-12" {
		t.Fatalf("General pool: %+v %v %v", rg, created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, pooled("", deptC), "", "evt-20", now); err != nil || created {
		t.Fatalf("General pool again: created=%v err=%v", created, err)
	}
	// An older warehouse (no pool) waits for the open pool-keyed restocks.
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku5, Qty: 2, MinQty: 10, Department: deptC}, "", "evt-21", now); err != nil || created {
		t.Fatalf("no pool while pool restocks open: created=%v err=%v", created, err)
	}

	// Switch-over: an open restock keyed by charged department counts for the
	// SKU whatever pool the warehouse now names, and its month still holds once closed.
	sku6 := "LS-" + strings.ToUpper(uuid.NewString()[:6])
	ro, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku6, Qty: 2, MinQty: 10, Department: deptA}, "", "evt-22", now)
	if err != nil || !created {
		t.Fatalf("old-style raise: %+v %v %v", ro, created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku6, Qty: 2, MinQty: 10, Department: deptB, StockDepartment: "Fleet", HasStockDepartment: true}, "", "evt-23", now); err != nil || created {
		t.Fatalf("pool event while old-style open: created=%v err=%v", created, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE requisitions SET status = 'Closed' WHERE id = $1::uuid`, ro.ID); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku6, Qty: 2, MinQty: 10, Department: deptB, StockDepartment: "Fleet", HasStockDepartment: true}, "", "evt-24", now); err != nil || created {
		t.Fatalf("pool event, old-style closed this month: created=%v err=%v", created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, LowStock{SKU: sku6, Qty: 2, MinQty: 10, Department: deptB, StockDepartment: "Fleet", HasStockDepartment: true}, "", "evt-25", now.AddDate(0, 1, 0)); err != nil || !created {
		t.Fatalf("pool event next month: created=%v err=%v", created, err)
	}
}
