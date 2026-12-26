package repo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/outbox"
)

type reserveFixture struct {
	vendorID, itemID, budgetID, reqID string
}

// reserveEnv: a 1000 envelope, an approved 600 requisition (pre-committed) and
// every new order held for approval (threshold 0), so Draft is reached only by
// sending an order back.
func reserveEnv(t *testing.T) (*Procurement, context.Context, reserveFixture) {
	t.Helper()
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(0)
	var f reserveFixture
	v, err := p.CreateVendor(ctx, "V "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "NET30", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	it, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Item", "Supplies", "ea", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	f.vendorID, f.itemID, f.budgetID = v.ID, it.ID, b.ID
	req, err := p.CreateRequisition(ctx, "Req", dept, "req-"+uuid.NewString(), "Medium", "", nil, 600, "", b.ID, "", "req")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "approver-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	f.reqID = req.ID
	return p, ctx, f
}

type stages struct{ pre, committed, remaining float64 }

func readStages(t *testing.T, p *Procurement, ctx context.Context, id string) (s stages) {
	t.Helper()
	if err := p.pool.QueryRow(ctx, `SELECT pre_committed, committed, remaining FROM budgets WHERE id = $1`, id).Scan(&s.pre, &s.committed, &s.remaining); err != nil {
		t.Fatal(err)
	}
	return
}

func wantStages(t *testing.T, p *Procurement, ctx context.Context, id, what string, pre, committed float64) {
	t.Helper()
	s := readStages(t, p, ctx, id)
	if s.pre != pre || s.committed != committed || s.remaining != 1000-pre-committed {
		t.Fatalf("%s: pre=%.0f committed=%.0f remaining=%.0f, want pre=%.0f committed=%.0f", what, s.pre, s.committed, s.remaining, pre, committed)
	}
}

func setStatus(t *testing.T, p *Procurement, ctx context.Context, poID, st string) error {
	t.Helper()
	_, err := p.UpdatePurchaseOrder(ctx, poID, nil, nil, nil, &st, nil, nil, nil, nil, "t")
	return err
}

// A draft reserves nothing; submitting reserves (and is refused over budget);
// sending it back releases and restores the requisition's pre-commit.
func TestDraftOrderReservesNothingUntilSubmitted(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "hard") // written for a hard stop
	p, ctx, f := reserveEnv(t)
	wantStages(t, p, ctx, f.budgetID, "requisition approved", 600, 0)

	po, err := p.CreatePurchaseOrder(ctx, f.vendorID, "PO", "", f.budgetID, f.reqID, nil,
		[]models.PoLine{{ItemID: f.itemID, Qty: 1, Price: 600}}, "buyer")
	if err != nil || po.Status != "Pending Approval" {
		t.Fatalf("create: %+v %v", po, err)
	}
	// Created non-draft: reserves at once and converts the pre-commit.
	wantStages(t, p, ctx, f.budgetID, "created pending", 0, 600)

	if err := setStatus(t, p, ctx, po.ID, "Draft"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, f.budgetID, "back to draft", 600, 0)
	var released, committed bool
	p.pool.QueryRow(ctx, `SELECT pre_released FROM requisitions WHERE id = $1`, f.reqID).Scan(&released)
	p.pool.QueryRow(ctx, `SELECT budget_committed FROM purchase_orders WHERE id = $1`, po.ID).Scan(&committed)
	if released || committed {
		t.Fatalf("pre_released=%v budget_committed=%v after draft", released, committed)
	}
	// Back to draft again is a no-op.
	if err := setStatus(t, p, ctx, po.ID, "Draft"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, f.budgetID, "draft again", 600, 0)

	// The total can change while Draft without any budget check.
	big := []models.PoLine{{ItemID: f.itemID, Qty: 1, Price: 5000}}
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, nil, nil, nil, &big, nil, "t"); err != nil {
		t.Fatalf("edit total in draft: %v", err)
	}
	wantStages(t, p, ctx, f.budgetID, "draft edited", 600, 0)

	// Submitting it over budget is refused and it stays a draft holding nothing.
	if err := setStatus(t, p, ctx, po.ID, "Pending Approval"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("over-budget submit: %v", err)
	}
	wantStages(t, p, ctx, f.budgetID, "refused submit", 600, 0)
	if got, _ := p.GetPurchaseOrder(ctx, po.ID); got.Status != "Draft" {
		t.Fatalf("status after refused submit = %s", got.Status)
	}

	// Back within the envelope, submitting reserves and converts the pre-commit.
	small := []models.PoLine{{ItemID: f.itemID, Qty: 1, Price: 700}}
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, nil, nil, nil, &small, nil, "t"); err != nil {
		t.Fatal(err)
	}
	if err := setStatus(t, p, ctx, po.ID, "Pending Approval"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	wantStages(t, p, ctx, f.budgetID, "submitted", 0, 700)

	// Rejecting still releases (existing rule), and a repeat submit books once.
	if err := setStatus(t, p, ctx, po.ID, "Draft"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, f.budgetID, "draft after submit", 600, 0)
	if err := setStatus(t, p, ctx, po.ID, "Pending Approval"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, f.budgetID, "resubmitted", 0, 700)
}

// An order moved to a new budget while Draft books nothing on the new one until
// it is submitted.
func TestDraftOrderBudgetChangeBooksNothing(t *testing.T) {
	p, ctx, f := reserveEnv(t)
	po, err := p.CreatePurchaseOrder(ctx, f.vendorID, "PO", "", f.budgetID, "", nil,
		[]models.PoLine{{ItemID: f.itemID, Qty: 1, Price: 100}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if err := setStatus(t, p, ctx, po.ID, "Draft"); err != nil {
		t.Fatal(err)
	}
	other, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, uniqueDept(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, nil, nil, &other.ID, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, other.ID, "moved while draft", 0, 0)
	if err := setStatus(t, p, ctx, po.ID, "Pending Approval"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, other.ID, "submitted on new budget", 0, 100)
}

// Awards raise their order through applyPOEncumbrance: a Draft order books
// nothing and keeps the requisition's pre-commit, a non-draft one books.
func TestAwardReservationFollowsOrderStatus(t *testing.T) {
	p, ctx, f := reserveEnv(t)
	for _, tc := range []struct {
		status         string
		pre, committed float64
	}{{"Draft", 600, 0}, {"Pending Approval", 0, 600}} {
		var poID string
		if err := p.pool.QueryRow(ctx, `
			INSERT INTO purchase_orders (doc_no, vendor_id, title, total, currency, status, budget_id, requisition_id)
			VALUES ($1,$2,'award',600,'UGX',$3,$4,$5) RETURNING id::text`,
			"PO-T-"+uuid.NewString()[:8], f.vendorID, tc.status, f.budgetID, f.reqID).Scan(&poID); err != nil {
			t.Fatal(err)
		}
		tx, _ := p.pool.Begin(ctx)
		if err := p.applyPOEncumbrance(ctx, tx, poID, f.budgetID, f.reqID, decimal.NewFromInt(600)); err != nil {
			t.Fatalf("%s: %v", tc.status, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		wantStages(t, p, ctx, f.budgetID, "award "+tc.status, tc.pre, tc.committed)
	}
}

// Deleting an approved requisition gives back the base amount frozen at
// approval (not the raw total) and tells Finance.
func TestRequisitionDeleteReleasesBaseAmountAndEmits(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetOutbox(outbox.NewStore(p.pool))
	cur := "X" + uuid.NewString()[:5]
	if err := p.UpsertFXRate(ctx, cur, "", 4000, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	req, err := p.CreateRequisition(ctx, "FX", dept, "r-"+uuid.NewString(), "Medium", "", nil, 100, cur, b.ID, "", "r")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "approver-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	var pre float64
	p.pool.QueryRow(ctx, `SELECT pre_committed FROM budgets WHERE id = $1`, b.ID).Scan(&pre)
	if pre != 400_000 {
		t.Fatalf("pre-commit after approval = %v, want 400000 base", pre)
	}
	snaps := func() (n int) {
		p.pool.QueryRow(ctx, `SELECT count(*) FROM procurement_event_outbox WHERE event_key = $1`, b.ID).Scan(&n)
		return
	}
	before := snaps()
	if err := p.DeleteRequisition(ctx, req.ID, "t"); err != nil {
		t.Fatal(err)
	}
	p.pool.QueryRow(ctx, `SELECT pre_committed FROM budgets WHERE id = $1`, b.ID).Scan(&pre)
	if pre != 0 {
		t.Fatalf("pre-commit after delete = %v, want 0 (raw total would leave 399900)", pre)
	}
	if snaps() != before+1 {
		t.Fatalf("snapshots %d -> %d, want one more", before, snaps())
	}
}

// Drafts that reserved under the old rule are found by a dry run and released
// by an apply, once.
func TestReleaseDraftReservations(t *testing.T) {
	p, ctx, f := reserveEnv(t)
	po, err := p.CreatePurchaseOrder(ctx, f.vendorID, "PO", "", f.budgetID, f.reqID, nil,
		[]models.PoLine{{ItemID: f.itemID, Qty: 1, Price: 600}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	// The old rule's leftover: Draft, still committed.
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Draft' WHERE id = $1`, po.ID); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, f.budgetID, "legacy draft", 0, 600)
	mine := func(rows []DraftReservation) *DraftReservation {
		for i := range rows {
			if rows[i].POID == po.ID {
				return &rows[i]
			}
		}
		return nil
	}
	rows, err := p.ReleaseDraftReservations(ctx, false, "t")
	if err != nil {
		t.Fatal(err)
	}
	if r := mine(rows); r == nil || r.OpenBase != 600 || r.BudgetID != f.budgetID {
		t.Fatalf("dry run = %+v", rows)
	}
	wantStages(t, p, ctx, f.budgetID, "after dry run", 0, 600)

	rows, err = p.ReleaseDraftReservations(ctx, true, "t")
	if err != nil || mine(rows) == nil {
		t.Fatalf("apply = %+v %v", rows, err)
	}
	wantStages(t, p, ctx, f.budgetID, "after apply", 600, 0)
	rows, err = p.ReleaseDraftReservations(ctx, true, "t")
	if err != nil || mine(rows) != nil {
		t.Fatalf("second apply = %+v %v", rows, err)
	}
	wantStages(t, p, ctx, f.budgetID, "after second apply", 600, 0)
	// Submitting it now reserves again.
	if err := setStatus(t, p, ctx, po.ID, "Pending Approval"); err != nil {
		t.Fatal(err)
	}
	wantStages(t, p, ctx, f.budgetID, "submitted after reconcile", 0, 600)
}
