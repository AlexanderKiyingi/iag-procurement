package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/outbox"
)

// servicePO is an approved order for one stock item and one service.
func servicePO(t *testing.T, p *Procurement, ctx context.Context) (p3Fixture, []models.PoLine) {
	t.Helper()
	f := p3PO(t, p, ctx, [2]float64{1, 1})
	po, err := p.CreatePurchaseOrder(ctx, f.vendorID, "Boiler repair", "UGX", f.budgetID, "", nil, []models.PoLine{
		{ItemID: f.items[0], Qty: 2, Price: 100},
		{Description: " Boiler repair ", UOM: "job", Qty: 1, Price: 1000, WorkOrderNum: "WO-7"},
	}, "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	f.poID = po.ID
	got, err := p.GetPurchaseOrder(ctx, po.ID)
	if err != nil {
		t.Fatal(err)
	}
	return f, got.Items
}

func TestServiceOrderIsAcceptedThenExpensed(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetOutbox(outbox.NewStore(p.pool))
	if _, err := p.CreatePurchaseOrder(ctx, uuid.NewString(), "x", "UGX", "", "", nil, []models.PoLine{{Qty: 1, Price: 1}}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("a line that names nothing: %v", err)
	}
	f, lines := servicePO(t, p, ctx)
	svc := lines[1]
	if svc.ItemID != "" || svc.Description != "Boiler repair" || svc.UOM != "job" || svc.WorkOrderNum != "WO-7" || svc.MaxQty != 1 {
		t.Fatalf("service line = %+v", svc)
	}
	part := models.GrnLine{PoLineID: &svc.ID, Qty: 0.4}

	if _, err := receive(p, ctx, f, "Posted", part); !errors.Is(err, ErrConflict) {
		t.Fatalf("posted before acceptance: %v", err)
	}
	g, err := receive(p, ctx, f, "Draft", part)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sign := func(actor string, any bool, dept string) error {
		return p.AcceptService(ctx, g.ID, ServiceAcceptance{From: day, To: day.AddDate(0, 0, 6), Actor: actor, MayAcceptAny: any,
			OwnDept: func(d string) bool { return d == dept }})
	}
	if err := sign("Buyer@x", true, f.dept); !errors.Is(err, ErrForbidden) {
		t.Fatalf("buyer accepted their own order: %v", err)
	}
	if err := sign("someone@x", false, "OTHER"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another department: %v", err)
	}
	if err := sign("head@x", false, f.dept); err != nil {
		t.Fatalf("department head: %v", err)
	}
	if err := sign("head@x", false, f.dept); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted twice: %v", err)
	}

	// Changing what was accepted needs it accepted again.
	posted := "Posted"
	half := []models.GrnLine{{PoLineID: &svc.ID, Qty: 0.5}}
	if _, err := p.UpdateGrn(ctx, g.ID, nil, nil, nil, nil, &posted, &half, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("lines changed after acceptance: %v", err)
	}
	if out, err := p.UpdateGrn(ctx, g.ID, nil, nil, nil, nil, &posted, nil, nil, nil, nil, nil, "t"); err != nil ||
		out.Lines[0].Description != "Boiler repair" || out.Lines[0].UnitPrice != 1000 {
		t.Fatalf("%+v %v", out, err)
	}
	// Finance gets the value, none of it as stock; warehouse gets no line.
	var amount, stock, services string
	var hasLines bool
	if err := p.pool.QueryRow(ctx, `
		SELECT payload->'data'->>'amount', payload->'data'->>'inventory_value', payload->'data'->>'services', payload->'data' ? 'lines'
		FROM procurement_event_outbox WHERE event_type = 'procurement.grn.posted' AND payload->'data'->>'grn_id' = $1`, g.ID).
		Scan(&amount, &stock, &services, &hasLines); err != nil {
		t.Fatal(err)
	}
	if amount != "400.00" || stock != "0.00" || hasLines || !strings.Contains(services, `"work_order_num": "WO-7"`) {
		t.Fatalf("event: amount %s stock %s lines %v services %s", amount, stock, hasLines, services)
	}
	s := readReceiptState(t, p, ctx, f)
	if s.spent != 400 || s.qty[1] != 0.4 || s.status != "Partially Received" {
		t.Fatalf("after posting: %+v", s)
	}

	// Never beyond what was ordered, whatever the company allowance.
	p.SetOverReceiptTolerance(50)
	t.Cleanup(func() { p.SetOverReceiptTolerance(0) })
	if g, err = receive(p, ctx, f, "Draft", models.GrnLine{PoLineID: &svc.ID, Qty: 0.7}); err != nil {
		t.Fatal(err)
	}
	if err := sign("head@x", false, f.dept); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateGrn(ctx, g.ID, nil, nil, nil, nil, &posted, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("more work than ordered: %v", err)
	}

	// The list shows who accepted.
	grns, err := p.ListGrns(ctx, 100, 0, g.ID)
	if err != nil || len(grns) != 1 || grns[0].AcceptedBy != "head@x" || grns[0].ServiceTo != "2026-12-07" {
		t.Fatalf("%+v %v", grns, err)
	}
}

func TestServiceLineEditKeepsItsLine(t *testing.T) {
	p, ctx := testProcurement(t)
	f, lines := servicePO(t, p, ctx)
	next := []models.PoLine{{Description: "Boiler repair", UOM: "job", Qty: 1, Price: 900, WorkOrderNum: "WO-8"}, {ItemID: f.items[0], Qty: 2, Price: 100}}
	po, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, &next, nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	if got := po.Items[1]; got.ID != lines[1].ID || got.Price != 900 || got.WorkOrderNum != "WO-8" || po.Total != 1100 {
		t.Fatalf("%+v", po)
	}
}
