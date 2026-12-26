package repo

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Phase 1 of the procurement gap plan: dept-matched budgets, locked approved
// requisitions, imports re-approved, PO gate counting other pre-commits, and
// the finance-mirror over-commit alert. Requires TEST_DATABASE_URL.

func uniqueDept() string { return "D" + strings.ToUpper(uuid.NewString()[:7]) }

func TestRequisitionBudgetIsDeptMatchedOrResolved(t *testing.T) {
	p, ctx := testProcurement(t)
	dept, other := uniqueDept(), uniqueDept()
	own, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, other, "t")
	if err != nil {
		t.Fatal(err)
	}
	// Omitted budget resolves the dept's envelope.
	r, err := p.CreateRequisition(ctx, "Auto", dept, "a@x", "", "", nil, 10, "", "", "", "a@x")
	if err != nil || r.BudgetID != own.ID {
		t.Fatalf("resolve: %+v %v, want budget %s", r, err, own.ID)
	}
	// Another dept's budget is refused…
	_, err = p.CreateRequisition(ctx, "Cross", dept, "a@x", "", "", nil, 10, "", foreign.ID, "", "a@x")
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "belongs to "+other+", not "+dept) {
		t.Fatalf("cross-dept: %v", err)
	}
	// …unless the caller holds charge_other_dept.
	if _, err := p.CreateRequisition(WithChargeOtherDept(ctx), "Cross", dept, "a@x", "", "", nil, 10, "", foreign.ID, "", "a@x"); err != nil {
		t.Fatalf("charge_other_dept: %v", err)
	}
	// PATCH re-checks a budget change.
	fb := foreign.ID
	if _, err := p.UpdateRequisition(ctx, r.ID, nil, nil, nil, nil, nil, &fb, nil, nil, nil, "a@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("patch cross-dept: %v", err)
	}
	// No envelope for the dept at all is a 400, not a NULL budget.
	t.Setenv("PROCUREMENT_DEFAULT_BUDGET_ID", "")
	if _, err := p.CreateRequisition(ctx, "None", uniqueDept(), "a@x", "", "", nil, 10, "", "", "", "a@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no envelope: %v", err)
	}
	// The picker lists the dept's open envelopes with remaining.
	rows, err := p.ListBudgetsForDept(ctx, dept, true, 50, 0)
	if err != nil || len(rows) != 1 || rows[0].ID != own.ID || rows[0].Remaining != 1000 {
		t.Fatalf("picker: %+v %v", rows, err)
	}
}

func TestApprovedRequisitionIsLocked(t *testing.T) {
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.CreateRequisition(ctx, "Lock", dept, "req@x", "", "", nil, 400, "", b.ID, "", "req@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, r.ID, "boss@x", func(string) bool { return true }, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	total := 900.0
	if _, err := p.UpdateRequisition(ctx, r.ID, nil, nil, nil, nil, nil, nil, nil, &total, nil, "req@x"); !errors.Is(err, ErrConflict) ||
		!strings.Contains(err.Error(), "requisition is approved; amend it through the desk chain") {
		t.Fatalf("total edit after approval: %v", err)
	}
	pending := "Pending Approval"
	if _, err := p.UpdateRequisition(ctx, r.ID, nil, nil, nil, &pending, nil, nil, nil, nil, nil, "req@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reopen after approval: %v", err)
	}
	// Non-money edits still work, and re-sending the same total is not an edit.
	same, notes := 400.0, "still fine"
	if _, err := p.UpdateRequisition(ctx, r.ID, nil, nil, nil, nil, nil, nil, nil, &same, &notes, "req@x"); err != nil {
		t.Fatalf("notes edit: %v", err)
	}
	// Closing an approved, never-ordered requisition releases its pre-commit.
	closed := "Closed"
	if _, err := p.UpdateRequisition(ctx, r.ID, nil, nil, nil, &closed, nil, nil, nil, nil, nil, "req@x"); err != nil {
		t.Fatalf("close: %v", err)
	}
	var pre float64
	if err := p.pool.QueryRow(ctx, `SELECT pre_committed FROM budgets WHERE id = $1`, b.ID).Scan(&pre); err != nil {
		t.Fatal(err)
	}
	if pre != 0 {
		t.Fatalf("pre_committed after close = %.2f, want 0", pre)
	}
}

func TestImportsLandPendingWithUpstreamApproval(t *testing.T) {
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	up := &models.UpstreamApproval{System: "project-management", Ref: "77", ApprovedAt: "2026-12-01T00:00:00Z"}
	r, err := p.ImportPMRequisition(ctx, PMImport{
		PMID: uuid.NewString(), OwnerUserID: "o", Kind: PMKindCash, Title: "PM", Dept: dept, Requester: "pm@x",
		Status: "Approved", Total: 10, Currency: "UGX", BudgetID: b.ID, Upstream: up,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "Pending Approval" {
		t.Fatalf("status = %q, want Pending Approval", r.Status)
	}
	notes := "x"
	got, err := p.UpdateRequisition(ctx, r.ID, nil, nil, nil, nil, nil, nil, nil, nil, &notes, "t")
	if err != nil {
		t.Fatal(err)
	}
	if got.UpstreamApproval == nil || got.UpstreamApproval.System != "project-management" || got.UpstreamApproval.Ref != "77" {
		t.Fatalf("upstream = %+v", got.UpstreamApproval)
	}
	var committed bool
	if err := p.pool.QueryRow(ctx, `SELECT budget_committed FROM requisitions WHERE id = $1`, r.ID).Scan(&committed); err != nil || committed {
		t.Fatalf("an import must not pre-commit before procurement approves it: %v %v", committed, err)
	}
}

func TestPOGateCountsOtherDocumentsPreCommits(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "hard") // written for a hard stop
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(1_000_000_000)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	all := func(string) bool { return true }
	mk := func(total float64) string {
		r, err := p.CreateRequisition(ctx, "R", dept, "req@x", "", "", nil, total, "", b.ID, "", "req@x")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.ApproveRequisitionTier(ctx, r.ID, "boss@x", all, ""); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	mk(600)
	reqB := mk(300)
	vendorID, itemID, _, _ := receivingFixture(t, p, ctx, 1)
	// B's own 300 is netted out, A's 600 is not: 500 + 600 > 1000.
	if _, err := p.CreatePurchaseOrder(ctx, vendorID, "Too big", "", b.ID, reqB, nil,
		[]models.PoLine{{ItemID: itemID, Qty: 1, Price: 500}}, "buyer@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("over gate: %v", err)
	}
	// 400 + 600 = 1000 fits.
	if _, err := p.CreatePurchaseOrder(ctx, vendorID, "Fits", "", b.ID, reqB, nil,
		[]models.PoLine{{ItemID: itemID, Qty: 1, Price: 400}}, "buyer@x"); err != nil {
		t.Fatalf("within gate: %v", err)
	}
	var remaining float64
	if err := p.pool.QueryRow(ctx, `SELECT remaining FROM budgets WHERE id = $1`, b.ID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining < -0.005 {
		t.Fatalf("remaining went negative: %.2f", remaining)
	}
}

func TestFinanceMirrorFlagsOvercommitment(t *testing.T) {
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	entity := uuid.NewString()
	code := "FIN:" + entity + ":" + monthOffset(0) + ":5000:" + dept
	line := FinancePlanLine{Code: code, Period: monthOffset(0), Amount: money(1000), Dept: dept, Account: "5000", EntityID: entity, Version: 1}
	b, err := p.UpsertBudgetFromFinance(ctx, line)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.CreateRequisition(ctx, "R", dept, "req@x", "", "", nil, 800, "", b.ID, "", "req@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, r.ID, "boss@x", func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	line.Amount, line.Version = money(500), 2
	if _, err := p.UpsertBudgetFromFinance(ctx, line); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM notifications WHERE event_type = 'procurement.budget.overcommitted' AND title LIKE '%' || $1`, code).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("over-commit alerts = %d, want 1", n)
	}
}
