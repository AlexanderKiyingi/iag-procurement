package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// Database-backed coverage for migration 045 (budget planning). Requires
// TEST_DATABASE_URL; skipped otherwise.

func twelve(month int, qty float64) []float64 {
	out := make([]float64, 12)
	out[month-1] = qty
	return out
}

func TestBudgetPlanLifecycle(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	actor := "planner-" + uuid.NewString()
	budget, err := p.CreateBudget(ctx, "PLN-"+uuid.NewString(), "2027", 1_000_000, "Quality Control", actor)
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	other, err := p.CreateBudget(ctx, "PLN-"+uuid.NewString(), "2027", 500_000, "HR", actor)
	if err != nil {
		t.Fatalf("other budget: %v", err)
	}

	pb, err := p.PlanBudgetByID(ctx, budget.ID)
	if err != nil || pb.Year != 2027 || pb.Dept != "Quality Control" || pb.Closed {
		t.Fatalf("plan budget = %+v, %v", pb, err)
	}

	// Objectives: ref is unique per allocation.
	objID, err := p.SaveObjective(ctx, budget.ID, "", ObjectiveInput{Ref: "O1", Title: "Cup every lot", KPI: "100% cupped"}, actor)
	if err != nil {
		t.Fatalf("objective: %v", err)
	}
	if _, err := p.SaveObjective(ctx, budget.ID, "", ObjectiveInput{Ref: "O1", Title: "dup", KPI: "x"}, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate ref: %v", err)
	}
	if _, err := p.SaveObjective(ctx, other.ID, "", ObjectiveInput{Ref: "O1", Title: "same ref elsewhere", KPI: "x"}, actor); err != nil {
		t.Fatalf("same ref on another allocation: %v", err)
	}
	if _, err := p.SaveObjective(ctx, budget.ID, "", ObjectiveInput{Ref: "O2", Title: "no kpi"}, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("missing kpi: %v", err)
	}

	// Activities: Monday, in the allocation year, delayed needs recovery.
	act := ActivityInput{ObjectiveID: objID, Ref: "A1", WeekStart: "2027-01-04", Title: "Buy cupping kit", Deliverable: "Kit in lab"}
	for name, mut := range map[string]func(*ActivityInput){
		"not a Monday":      func(a *ActivityInput) { a.WeekStart = "2027-01-05" },
		"wrong year":        func(a *ActivityInput) { a.WeekStart = "2026-12-28" },
		"delayed, no date":  func(a *ActivityInput) { a.Status = "Delayed" },
		"bad status":        func(a *ActivityInput) { a.Status = "Sometime" },
		"objective missing": func(a *ActivityInput) { a.ObjectiveID = uuid.NewString() },
	} {
		in := act
		mut(&in)
		if _, err := p.SaveActivity(ctx, budget.ID, "", in, actor); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
	actID, err := p.SaveActivity(ctx, budget.ID, "", act, actor)
	if err != nil {
		t.Fatalf("activity: %v", err)
	}

	// Work lines: twelve quantities, at least one above zero.
	line := WorkLineInput{ActivityID: actID, Ref: "W1", Title: "Cupping spoons", Unit: "pc", UnitCost: 1000, MonthlyQty: twelve(1, 10)}
	bad := line
	bad.MonthlyQty = make([]float64, 11)
	if _, err := p.SaveWorkLine(ctx, budget.ID, "", bad, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("eleven months: %v", err)
	}
	bad.MonthlyQty = make([]float64, 12)
	if _, err := p.SaveWorkLine(ctx, budget.ID, "", bad, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("all zero: %v", err)
	}
	lineID, err := p.SaveWorkLine(ctx, budget.ID, "", line, actor)
	if err != nil {
		t.Fatalf("work line: %v", err)
	}

	// Plan items sit in their activity's quarter.
	item := PlanItemInput{WorkLineID: lineID, Ref: "P1", Item: "Cupping spoons", Quarter: 2, Qty: 5, EstUnitPrice: 900}
	if _, err := p.SavePlanItem(ctx, budget.ID, "", item, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("wrong quarter: %v", err)
	}
	item.Quarter = 1
	itemID, err := p.SavePlanItem(ctx, budget.ID, "", item, actor)
	if err != nil {
		t.Fatalf("plan item: %v", err)
	}
	// Another allocation's line is not this plan's.
	if _, err := p.SavePlanItem(ctx, other.ID, "", item, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("cross-allocation line: %v", err)
	}

	// The activity cannot leave Q1 while a plan item sits there; it can move within it.
	moved := act
	moved.WeekStart = "2027-04-05"
	if _, err := p.SaveActivity(ctx, budget.ID, actID, moved, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("quarter move: %v", err)
	}
	moved.WeekStart = "2027-02-01"
	if _, err := p.SaveActivity(ctx, budget.ID, actID, moved, actor); err != nil {
		t.Fatalf("move within Q1: %v", err)
	}

	// Entries others depend on cannot go.
	if err := p.DeletePlanEntry(ctx, budget.ID, "objectives", objID, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete objective with activities: %v", err)
	}
	if err := p.DeletePlanEntry(ctx, budget.ID, "work-lines", lineID, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete line with items: %v", err)
	}
	if err := p.DeletePlanEntry(ctx, other.ID, "items", itemID, actor); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete through another allocation: %v", err)
	}

	// Quarterly caps are advisory but never above the allocation.
	if err := p.SetQuarterCaps(ctx, budget.ID, []float64{400_000, 400_000, 400_000, 1}, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("caps above allocation: %v", err)
	}
	if err := p.SetQuarterCaps(ctx, budget.ID, []float64{1, 2, 3}, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("three caps: %v", err)
	}
	if err := p.SetQuarterCaps(ctx, budget.ID, []float64{250_000, 250_000, 250_000, 100_000}, actor); err != nil {
		t.Fatalf("caps: %v", err)
	}

	// A requisition links to an item on its own budget only.
	req, err := p.CreateRequisition(ctx, "Plan link "+uuid.NewString(), "QC", actor, "Medium", "", nil, 4500, "", budget.ID, "", actor)
	if err != nil {
		t.Fatalf("requisition: %v", err)
	}
	otherReq, err := p.CreateRequisition(ctx, "Plan link "+uuid.NewString(), "HR", actor, "Medium", "", nil, 100, "", other.ID, "", actor)
	if err != nil {
		t.Fatalf("other requisition: %v", err)
	}
	if _, err := p.UpdateRequisition(ctx, otherReq.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, actor,
		RequisitionAssignment{PlanItemID: strp(itemID)}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("link across budgets: %v", err)
	}
	r, err := p.UpdateRequisition(ctx, req.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, actor,
		RequisitionAssignment{PlanItemID: strp(itemID)})
	if err != nil || r.PlanItemID != itemID {
		t.Fatalf("link: %v %+v", err, r)
	}

	plan, err := p.GetBudgetPlan(ctx, budget.ID)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(plan.Objectives) != 1 || len(plan.Activities) != 1 || len(plan.WorkLines) != 1 || len(plan.Items) != 1 {
		t.Fatalf("plan sizes: %+v", plan)
	}
	if a := plan.Activities[0]; a.Quarter != 1 || a.WeekStart != "2027-02-01" || a.Status != "Planned" {
		t.Fatalf("activity = %+v", a)
	}
	if l := plan.WorkLines[0]; l.Total != 10_000 || len(l.MonthlyQty) != 12 {
		t.Fatalf("work line = %+v", l)
	}
	if it := plan.Items[0]; it.EstTotal != 4500 || it.LinkedRequests != 1 || it.Status != "Planned" {
		t.Fatalf("item = %+v", it)
	}
	q1 := plan.Quarters[0]
	if q1.Cap == nil || *q1.Cap != 250_000 || q1.WorkPlan != 10_000 || q1.PlanEstimate != 4500 {
		t.Fatalf("Q1 = %+v", q1)
	}
	if q4 := plan.Quarters[3]; q4.Cap == nil || *q4.Cap != 100_000 || q4.WorkPlan != 0 {
		t.Fatalf("Q4 = %+v", q4)
	}

	// Clearing caps; removing the item unlinks the request.
	if err := p.SetQuarterCaps(ctx, budget.ID, nil, actor); err != nil {
		t.Fatalf("clear caps: %v", err)
	}
	if err := p.DeletePlanEntry(ctx, budget.ID, "items", itemID, actor); err != nil {
		t.Fatalf("delete item: %v", err)
	}
	var linked bool
	if err := pool.QueryRow(ctx, `SELECT plan_item_id IS NOT NULL FROM requisitions WHERE id = $1`, req.ID).Scan(&linked); err != nil || linked {
		t.Fatalf("request still linked: %v %v", linked, err)
	}
	plan, err = p.GetBudgetPlan(ctx, budget.ID)
	if err != nil || plan.Quarters[0].Cap != nil || len(plan.Items) != 0 {
		t.Fatalf("after clear: %+v %v", plan, err)
	}

	// Every change is on the allocation's history.
	var audited int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE target = $1 AND action LIKE 'plan_%'`, budget.ID).Scan(&audited); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if audited < 7 {
		t.Fatalf("audit entries = %d", audited)
	}

	// A closed allocation's plan is read-only.
	if _, err := pool.Exec(ctx, `UPDATE budgets SET period_closed_at = NOW() WHERE id = $1`, budget.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := p.SaveObjective(ctx, budget.ID, "", ObjectiveInput{Ref: "O9", Title: "late", KPI: "x"}, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("write to closed allocation: %v", err)
	}
	list, err := p.ListPlanBudgets(ctx, func(dept string) bool { return CanonicalDeptCode(dept) == "HR" })
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, b := range list {
		if b.ID == budget.ID || CanonicalDeptCode(b.Dept) != "HR" {
			t.Fatalf("list leaked %+v", b)
		}
	}
}
