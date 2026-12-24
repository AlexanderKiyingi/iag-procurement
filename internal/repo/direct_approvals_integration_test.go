package repo

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/rbac"
)

// queued reports whether id is in actor's direct queue, and at which tier.
func queued(t *testing.T, p *Procurement, actor, id string, perms ...string) (bool, int) {
	t.Helper()
	items, err := p.DirectApprovalQueue(context.Background(), actor, permSet(perms...))
	if err != nil {
		t.Fatalf("DirectApprovalQueue: %v", err)
	}
	for _, it := range items {
		if it.ID == id {
			return true, it.Tier
		}
	}
	return false, 0
}

// The queue lists exactly what the approve endpoints would accept from the
// caller: the next unsigned band, never the requester's own, never twice.
func TestDirectApprovalQueueFollowsTheApproveRules(t *testing.T) {
	p, ctx := testProcurement(t)
	const rt1, rt2 = "procurement.approve_requisition_tier1", "procurement.approve_requisition_tier2"
	chg := rbac.ChangeRequisition
	requester, sup, mgr := mail("req"), mail("sup"), mail("mgr")
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 50_000_000, "Ops", mgr)
	if err != nil {
		t.Fatal(err)
	}
	// 10M crosses the 0 and 5M bands: two signatures.
	req, err := p.CreateRequisition(ctx, "Chairs", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b.ID, "", requester)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := queued(t, p, requester, req.ID, chg, rt1, rt2); ok {
		t.Fatal("the requester must not see their own requisition")
	}
	if ok, tier := queued(t, p, sup, req.ID, chg, rt1); !ok || tier != 1 {
		t.Fatalf("tier-1 holder: ok=%v tier=%d, want tier 1", ok, tier)
	}
	if ok, _ := queued(t, p, sup, req.ID, chg, rt2); ok {
		t.Fatal("tier 1 is next: a tier-2-only holder must not see it")
	}
	if ok, _ := queued(t, p, sup, req.ID, rt1); ok {
		t.Fatal("without change_requisition the approve route refuses, so it must not be listed")
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, sup, permSet(rt1), ""); err != nil {
		t.Fatal(err)
	}
	if ok, _ := queued(t, p, sup, req.ID, chg, rt1, rt2); ok {
		t.Fatal("someone who has signed a band must not see it again")
	}
	if ok, tier := queued(t, p, mgr, req.ID, chg, rt2); !ok || tier != 2 {
		t.Fatalf("after tier 1: ok=%v tier=%d, want tier 2", ok, tier)
	}

	// A requisition on a desk chain is the desk queue's, not this one.
	onDesk, err := p.CreateRequisition(ctx, "Desk", "Ops", requester, "Medium", "", nil, 1_000, "UGX", b.ID, "", requester)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO requisition_approval_state (requisition_id, chain_key, status, desk, stage_index, amount, requester)
		VALUES ($1, 'requisition', 'in_flight', 'hod', 0, 1000, $2)`, onDesk.ID, requester); err != nil {
		t.Fatalf("desk state fixture: %v", err)
	}
	if ok, _ := queued(t, p, sup, onDesk.ID, chg, rt1, rt2); ok {
		t.Fatal("a requisition on a desk chain must not be listed")
	}
}

func TestDirectApprovalQueuePurchaseOrders(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(0)
	b, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 100_000_000, uniqueDept(), "t")
	vendorID, itemID, _, _ := receivingFixture(t, p, ctx, 1)
	p.SetApprovalThreshold(0)
	creator, a1, a2 := mail("buyer"), mail("a1"), mail("a2")
	po, err := p.CreatePurchaseOrder(ctx, vendorID, "Big", "UGX", b.ID, "", nil,
		[]models.PoLine{{ItemID: itemID, Qty: 1, Price: 6_000_000}}, creator)
	if err != nil {
		t.Fatal(err)
	}
	const t1, t2 = "procurement.approve_purchase_order_tier1", "procurement.approve_purchase_order_tier2"
	if ok, _ := queued(t, p, creator, po.ID, t1, t2); ok {
		t.Fatal("the creator must not see their own order")
	}
	if ok, tier := queued(t, p, a1, po.ID, t1); !ok || tier != 1 {
		t.Fatalf("tier-1 holder: ok=%v tier=%d", ok, tier)
	}
	if _, _, err := p.ApprovePurchaseOrder(ctx, po.ID, a1, permSet(t1), ""); err != nil {
		t.Fatal(err)
	}
	if ok, _ := queued(t, p, a1, po.ID, t1, t2); ok {
		t.Fatal("a1 has signed: not again")
	}
	if ok, tier := queued(t, p, a2, po.ID, t2); !ok || tier != 2 {
		t.Fatalf("after tier 1: ok=%v tier=%d, want tier 2", ok, tier)
	}
}
