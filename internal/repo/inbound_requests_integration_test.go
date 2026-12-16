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
}
