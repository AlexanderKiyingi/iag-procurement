package repo

import (
	"errors"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Phase 2 of the procurement gap plan: approval controls. Requires
// TEST_DATABASE_URL.

func TestDeskSkipsAreLimitedToSkippableDesks(t *testing.T) {
	ctx, f := deskTestPool(t)
	for _, bad := range []string{"gm", "ceo", "accounts"} {
		reqID, _, requester := f.newRequisition(ctx, 25_000_000)
		if _, err := f.p.OpenDeskChain(ctx, reqID, ChainRequisition, requester, []approvalchain.DeskKey{approvalchain.DeskKey(bad)}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("skip %s: want ErrInvalidArgument, got %v", bad, err)
		}
	}
	reqID, _, requester := f.newRequisition(ctx, 25_000_000)
	if _, err := f.p.OpenDeskChain(ctx, reqID, ChainRequisition, requester, []approvalchain.DeskKey{"pm"}); err != nil {
		t.Fatalf("skip pm: %v", err)
	}
	sk, err := f.p.SkippableDesks(ctx)
	if err != nil || len(sk[ChainRequisition]) != 1 || sk[ChainRequisition][0] != "pm" {
		t.Fatalf("skippable = %v %v", sk, err)
	}
	// The matrix may never mark gm/ceo skippable.
	rows, err := f.p.ListDeskMatrix(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var chain []DeskRow
	for _, r := range rows {
		if r.ChainKey == ChainRequisition {
			if r.Desk == "gm" {
				r.Skippable = true
			}
			chain = append(chain, r)
		}
	}
	if _, err := f.p.ReplaceDeskChain(ctx, ChainRequisition, chain); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("skippable gm accepted: %v", err)
	}
}

func TestDeskChainRequesterIsTheRequisitionsRequester(t *testing.T) {
	ctx, f := deskTestPool(t)
	reqID, _, requester := f.newRequisition(ctx, 1_000_000)
	opener := "clerk-" + uuid.NewString()
	s, err := f.p.OpenDeskChain(ctx, reqID, ChainRequisition, opener, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Requester != requester {
		t.Fatalf("chain requester = %q, want the requisition's %q", s.Requester, requester)
	}
	// An import whose requester is a display name falls back to the opener.
	budget, err := f.p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1_000_000, "Ops", "t")
	if err != nil {
		t.Fatal(err)
	}
	imp, err := f.p.ImportPMRequisition(ctx, PMImport{PMID: uuid.NewString(), OwnerUserID: "o", Kind: PMKindCash,
		Title: "Imp", Dept: "Ops", Requester: "Asiimwe", Total: 10, Currency: "UGX", BudgetID: budget.ID})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := f.p.OpenDeskChain(ctx, imp.ID, ChainRequisition, opener, nil)
	if err != nil || s2.Requester != opener {
		t.Fatalf("import requester = %q %v, want opener", s2.Requester, err)
	}
}

func TestTierEndpointAllowListAndDeskExclusion(t *testing.T) {
	ctx, f := deskTestPool(t)
	all := func(string) bool { return true }
	reqID, _, _ := f.newRequisition(ctx, 1000)
	if err := f.exec(ctx, `UPDATE requisitions SET status = 'Draft' WHERE id = $1`, reqID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.p.ApproveRequisitionTier(ctx, reqID, "boss-"+uuid.NewString(), all, ""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("draft: want ErrInvalidArgument, got %v", err)
	}
	reqID2, _, requester := f.newRequisition(ctx, 1000)
	if _, err := f.p.OpenDeskChain(ctx, reqID2, ChainRequisition, requester, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.p.ApproveRequisitionTier(ctx, reqID2, "boss-"+uuid.NewString(), all, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("on desk chain: want ErrConflict, got %v", err)
	}
	if _, _, err := f.p.RejectRequisitionTiered(ctx, reqID2, "boss-"+uuid.NewString(), all, "no"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reject on desk chain: want ErrConflict, got %v", err)
	}
}

func TestMaterialStoresChainDoesNotPreCommit(t *testing.T) {
	ctx, f := deskTestPool(t)
	reqID, budgetID, requester := f.newRequisition(ctx, 1_000_000)
	if _, err := f.p.OpenDeskChain(ctx, reqID, ChainMaterialStores, requester, []approvalchain.DeskKey{"pm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.ApplyDeskTransition(ctx, reqID, func(e *approvalchain.Engine, s approvalchain.State) (approvalchain.State, error) {
		return e.Submit(s, approvalchain.ActorWithRole(requester, "Clerk"))
	}); err != nil {
		t.Fatal(err)
	}
	advance(t, f.p, ctx, reqID, deskActorFor("Quantity Surveyor"))
	s := advance(t, f.p, ctx, reqID, deskActorFor("Storekeeper"))
	if s.Status != approvalchain.StatusApproved {
		t.Fatalf("status = %s", s.Status)
	}
	var pre float64
	var committed bool
	if err := f.pool.QueryRow(ctx, `SELECT b.pre_committed, r.budget_committed FROM budgets b, requisitions r WHERE b.id = $1 AND r.id = $2`,
		budgetID, reqID).Scan(&pre, &committed); err != nil {
		t.Fatal(err)
	}
	if pre != 0 || committed {
		t.Fatalf("stores issue pre-committed %.2f (flag %v)", pre, committed)
	}
}

func TestPurchaseOrderTieredApproval(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(0) // every PO needs approval
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 100_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	vendorID, itemID, _, _ := receivingFixture(t, p, ctx, 1)
	p.SetApprovalThreshold(0)
	creator := "buyer-" + uuid.NewString()
	po, err := p.CreatePurchaseOrder(ctx, vendorID, "Big", "UGX", b.ID, "", nil,
		[]models.PoLine{{ItemID: itemID, Qty: 1, Price: 6_000_000}}, creator)
	if err != nil {
		t.Fatal(err)
	}
	if po.Status != "Pending Approval" || po.DocNo == "" {
		t.Fatalf("created %q docNo %q", po.Status, po.DocNo)
	}
	perms := func(codes ...string) func(string) bool {
		return func(c string) bool {
			for _, x := range codes {
				if x == c {
					return true
				}
			}
			return false
		}
	}
	t1, t2 := "procurement.approve_purchase_order_tier1", "procurement.approve_purchase_order_tier2"
	if _, _, err := p.ApprovePurchaseOrder(ctx, po.ID, creator, perms(t1, t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("creator signed: %v", err)
	}
	a1 := "a1-" + uuid.NewString()
	_, ap, err := p.ApprovePurchaseOrder(ctx, po.ID, a1, perms(t1), "ok")
	if err != nil || ap.Complete || len(ap.RequiredTiers) != 2 || len(ap.Signed) != 1 || ap.Signed[0].By != a1 {
		t.Fatalf("tier1: %+v %v", ap, err)
	}
	if _, _, err := p.ApprovePurchaseOrder(ctx, po.ID, a1, perms(t1, t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("same approver twice: %v", err)
	}
	a2 := "a2-" + uuid.NewString()
	if _, _, err := p.ApprovePurchaseOrder(ctx, po.ID, a2, perms(t1), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("tier2 without perm: %v", err)
	}
	got, ap, err := p.ApprovePurchaseOrder(ctx, po.ID, a2, perms(t2), "")
	if err != nil || !ap.Complete || got.Status != "Approved" {
		t.Fatalf("tier2: %+v %+v %v", got, ap, err)
	}

	// PATCH cannot set approval statuses…
	rejected := "Rejected"
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, &rejected, nil, nil, nil, nil, creator); !errors.Is(err, ErrPOStatusViaActions) {
		t.Fatalf("PATCH Rejected: %v", err)
	}
	// …re-sending the current one is not a change…
	approved := "Approved"
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, &approved, nil, nil, nil, nil, creator); err != nil {
		t.Fatalf("PATCH same status: %v", err)
	}
	// …and a changed total sends it back with signatures cleared.
	lines := []models.PoLine{{ItemID: itemID, Qty: 1, Price: 7_000_000}}
	back, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, nil, nil, nil, &lines, nil, creator)
	if err != nil || back.Status != "Pending Approval" {
		t.Fatalf("line edit: %+v %v", back, err)
	}
	ap, err = p.GetPOApproval(ctx, po.ID)
	if err != nil || len(ap.Signed) != 0 || ap.Complete {
		t.Fatalf("after edit: %+v %v", ap, err)
	}
	// Reject releases the encumbrance.
	if _, _, err := p.RejectPurchaseOrder(ctx, po.ID, a1, perms(t1), "too dear"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	var committed float64
	if err := p.pool.QueryRow(ctx, `SELECT committed FROM budgets WHERE id = $1`, b.ID).Scan(&committed); err != nil {
		t.Fatal(err)
	}
	if committed != 0 {
		t.Fatalf("committed after reject = %.2f", committed)
	}
}

func TestPOAndAwardNeedApprovedRequisitionAndActiveSupplier(t *testing.T) {
	p, ctx := testProcurement(t)
	vendorID, itemID, budgetID, _ := receivingFixture(t, p, ctx, 1)
	req, err := p.CreateRequisition(ctx, "Pending", "Ops", "req@x", "", "", nil, 10, "", budgetID, "", "req@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreatePurchaseOrder(ctx, vendorID, "PO", "", budgetID, req.ID, nil,
		[]models.PoLine{{ItemID: itemID, Qty: 1, Price: 10}}, "buyer@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("PO on pending requisition: %v", err)
	}
	// An RFQ itself needs the approved requisition now (plan 4.5).
	if _, err := p.CreateRfq(ctx, RfqInput{Title: "RFQ", Invited: []string{vendorID}, RequisitionID: req.ID}, "buyer@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("RFQ on pending requisition: %v", err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "boss@x", func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	unsealed := false
	rfq, err := p.CreateRfq(ctx, RfqInput{Title: "RFQ", Invited: []string{vendorID}, RequisitionID: req.ID, Sealed: &unsealed,
		Lines: []RfqLineInput{{ItemID: itemID, Qty: 1}}}, "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	q, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: vendorID, Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: rfq.Lines[0].ID, UnitPrice: 10, Qty: 1}}}, "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	// The requisition went back to pending: award is refused like a PO.
	if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET status = 'Pending Approval' WHERE id = $1`, req.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AwardRfq(ctx, rfq.ID, q.ID, "", "best price", "", nil, "buyer@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("award on pending requisition: %v", err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET status = 'Approved' WHERE id = $1`, req.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET quality_status = 'suspended' WHERE id = $1`, vendorID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AwardRfq(ctx, rfq.ID, q.ID, "", "best price", "", nil, "buyer@x"); !errors.Is(err, ErrSupplierSuspended) {
		t.Fatalf("award to suspended supplier: %v", err)
	}
}
