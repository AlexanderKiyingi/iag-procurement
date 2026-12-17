package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// Database-backed coverage for migration 046 (requisition line items).
// Requires TEST_DATABASE_URL.

func linesp(l ...RequisitionLineInput) *[]RequisitionLineInput { return &l }

func TestRequisitionLinesLifecycle(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	p.SetApprovalThreshold(1_000_000_000)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "RL-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	item, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Cupping spoon", "Lab", "pc", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}

	// Bad lines are refused before anything is written.
	if _, err := p.CreateRequisition(ctx, "Bad", dept, "r@x", "", "", nil, 0, "UGX", b.ID, "", "r@x",
		RequisitionAssignment{Lines: linesp(RequisitionLineInput{Description: "x", Qty: 0})}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero qty: %v", err)
	}
	if _, err := p.CreateRequisition(ctx, "Bad", dept, "r@x", "", "", nil, 0, "UGX", b.ID, "", "r@x",
		RequisitionAssignment{Lines: linesp(RequisitionLineInput{Qty: 1})}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no item or description: %v", err)
	}

	// Priced lines set the total; an item fills the description and unit.
	req, err := p.CreateRequisition(ctx, "Lab kit", dept, "r@x", "", "", nil, 1, "UGX", b.ID, "", "r@x",
		RequisitionAssignment{Lines: linesp(
			RequisitionLineInput{ItemID: item.ID, Qty: 10, EstUnitPrice: 1500},
			RequisitionLineInput{Description: "Sample bags", Qty: 200, UOM: "bag", EstUnitPrice: 50},
		)})
	if err != nil {
		t.Fatal(err)
	}
	if req.Total != 25_000 || len(req.Lines) != 2 {
		t.Fatalf("created = total %v, lines %+v", req.Total, req.Lines)
	}
	if l := req.Lines[0]; l.Description != "Cupping spoon" || l.UOM != "pc" || l.ItemID != item.ID || l.EstTotal != 15_000 || l.LineNo != 1 {
		t.Fatalf("line 1 = %+v", l)
	}

	// Unpriced lines leave the typed total alone.
	plain, err := p.CreateRequisition(ctx, "Plain", dept, "r@x", "", "", nil, 7_000, "UGX", b.ID, "", "r@x",
		RequisitionAssignment{Lines: linesp(RequisitionLineInput{Description: "Something", Qty: 1})})
	if err != nil || plain.Total != 7_000 || len(plain.Lines) != 1 {
		t.Fatalf("unpriced = %+v %v", plain, err)
	}

	// Before approval lines can be replaced; the total follows them.
	r, err := p.UpdateRequisition(ctx, req.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, "r@x",
		RequisitionAssignment{Lines: linesp(RequisitionLineInput{ItemID: item.ID, Qty: 4, EstUnitPrice: 1500})})
	if err != nil || r.Total != 6_000 || len(r.Lines) != 1 {
		t.Fatalf("replace = %+v %v", r, err)
	}
	list, err := p.ListRequisitions(ctx, 10, 0, "Lab kit")
	if err != nil || len(list) == 0 || len(list[0].Lines) != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}

	// After approval the lines are frozen like the total, but sending them
	// back unchanged is not an edit.
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "boss-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateRequisition(ctx, req.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, "r@x",
		RequisitionAssignment{Lines: linesp(RequisitionLineInput{ItemID: item.ID, Qty: 5, EstUnitPrice: 1500})}); !errors.Is(err, ErrRequisitionLocked) {
		t.Fatalf("edit approved lines: %v", err)
	}
	if r, err = p.UpdateRequisition(ctx, req.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, "r@x",
		RequisitionAssignment{Buyer: strp("buyer@x"), Lines: linesp(RequisitionLineInput{ItemID: item.ID, Qty: 4, EstUnitPrice: 1500})}); err != nil || r.Buyer != "buyer@x" {
		t.Fatalf("unchanged lines with an assignment: %v %+v", err, r)
	}

	// An RFQ raised without lines copies the requisition's.
	rfq, err := p.CreateRfq(ctx, RfqInput{Title: "Lab kit", RequisitionID: req.ID}, "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	if len(rfq.Lines) != 1 || rfq.Lines[0].ItemID == nil || *rfq.Lines[0].ItemID != item.ID || rfq.Lines[0].Qty != 4 || rfq.Lines[0].UOM != "pc" {
		t.Fatalf("rfq lines = %+v", rfq.Lines)
	}

	// Clearing: [] removes every line.
	if r, err = p.UpdateRequisition(ctx, plain.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, "r@x",
		RequisitionAssignment{Lines: linesp()}); err != nil || len(r.Lines) != 0 || r.Total != 7_000 {
		t.Fatalf("clear = %+v %v", r, err)
	}
}
