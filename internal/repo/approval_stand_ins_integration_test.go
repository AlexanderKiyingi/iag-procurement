package repo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"iag-procurement/backend/internal/models"
)

func mail(who string) string { return who + "-" + uuid.NewString()[:8] + "@t.test" }

func standIn(t *testing.T, p *Procurement, ctx context.Context, who, forUser string) *StandIn {
	t.Helper()
	day := today().Format("2006-01-02")
	to := today().AddDate(0, 0, 3).Format("2006-01-02")
	s, err := p.CreateStandIn(ctx, who, forUser, day, to, "away", "admin@t.test")
	if err != nil {
		t.Fatalf("stand-in: %v", err)
	}
	return s
}

func asFor(ctx context.Context, who, forUser string) context.Context {
	return WithActingFor(ctx, who, forUser)
}

func TestStandInTierRequisition(t *testing.T) {
	p, ctx := testProcurement(t)
	const t1, t2 = "procurement.approve_requisition_tier1", "procurement.approve_requisition_tier2"
	requester, sup, mgr, dep := mail("req"), mail("sup"), mail("mgr"), mail("dep")
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 50_000_000, "Ops", mgr)
	if err != nil {
		t.Fatal(err)
	}
	req, err := p.CreateRequisition(ctx, "Fuel", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b.ID, "", requester)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, sup, permSet(t1), ""); err != nil {
		t.Fatal(err)
	}

	// No record: refused.
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, dep, mgr), req.ID, dep, permSet(t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no record: %v", err)
	}
	rec := standIn(t, p, ctx, dep, mgr)
	// The stand-in must hold the permission themselves: none is lent.
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, dep, mgr), req.ID, dep, permSet(t1), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("without the permission: %v", err)
	}
	// Someone else cannot use dep's record.
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, mail("x"), mgr), req.ID, "", permSet(t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("someone else's record: %v", err)
	}
	// Ending the record stops it.
	if _, err := p.RevokeStandIn(ctx, rec.ID, "admin@t.test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, dep, mgr), req.ID, dep, permSet(t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked: %v", err)
	}
	standIn(t, p, ctx, dep, mgr)
	row, prog, err := p.ApproveRequisitionTier(asFor(ctx, dep, mgr), req.ID, dep, permSet(t2), "away")
	if err != nil || !prog.Complete || !strings.EqualFold(row.Status, "approved") {
		t.Fatalf("stand-in sign: %+v %v", row, err)
	}
	var by string
	if err := p.pool.QueryRow(ctx, `SELECT actor FROM requisition_approvals WHERE requisition_id=$1 AND tier=2`, req.ID).Scan(&by); err != nil {
		t.Fatal(err)
	}
	if by != dep+" for "+mgr {
		t.Fatalf("signature = %q", by)
	}
}

func TestStandInKeepsFourEyesForBothPeople(t *testing.T) {
	p, ctx := testProcurement(t)
	const t1, t2 = "procurement.approve_requisition_tier1", "procurement.approve_requisition_tier2"
	requester, x, y := mail("req"), mail("x"), mail("y")
	b, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 50_000_000, "Ops", y)

	// The requester is the person covered: the stand-in cannot sign for them.
	standIn(t, p, ctx, x, requester)
	r1, _ := p.CreateRequisition(ctx, "A", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b.ID, "", requester)
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, x, requester), r1.ID, x, permSet(t1), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("signing for the requester: %v", err)
	}
	// The requester is the stand-in: cannot sign for a colleague either.
	standIn(t, p, ctx, requester, y)
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, requester, y), r1.ID, requester, permSet(t1), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("requester as stand-in: %v", err)
	}

	// X signs tier 1 for Y; then neither X nor Y can sign tier 2.
	r2, _ := p.CreateRequisition(ctx, "B", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b.ID, "", requester)
	standIn(t, p, ctx, x, y)
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, x, y), r2.ID, x, permSet(t1), ""); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{x, y} {
		if _, _, err := p.ApproveRequisitionTier(ctx, r2.ID, who, permSet(t1, t2), ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s signed a second level: %v", who, err)
		}
	}
	// And the other way round: Y signs tier 1 alone, X cannot then sign tier 2 for Y.
	r3, _ := p.CreateRequisition(ctx, "C", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b.ID, "", requester)
	if _, _, err := p.ApproveRequisitionTier(ctx, r3.ID, y, permSet(t1), ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ApproveRequisitionTier(asFor(ctx, x, y), r3.ID, x, permSet(t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stand-in clearing the second level for the first signer: %v", err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, r3.ID, x, permSet(t1, t2), ""); err != nil {
		t.Fatalf("x on their own account is a different person from y: %v", err)
	}
}

func TestStandInPurchaseOrderAndInvoice(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(0)
	dept := uniqueDept()
	b, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 100_000_000, dept, "t")
	vendorID, itemID, _, _ := receivingFixture(t, p, ctx, 1)
	p.SetApprovalThreshold(0)
	creator, a1, a2, dep := mail("buyer"), mail("a1"), mail("a2"), mail("dep")
	po, err := p.CreatePurchaseOrder(ctx, vendorID, "Big", "UGX", b.ID, "", nil,
		[]models.PoLine{{ItemID: itemID, Qty: 1, Price: 6_000_000}}, creator)
	if err != nil {
		t.Fatal(err)
	}
	const t1, t2 = "procurement.approve_purchase_order_tier1", "procurement.approve_purchase_order_tier2"
	standIn(t, p, ctx, dep, creator)
	if _, _, err := p.ApprovePurchaseOrder(asFor(ctx, dep, creator), po.ID, dep, permSet(t1), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("signing for the creator: %v", err)
	}
	if _, _, err := p.ApprovePurchaseOrder(ctx, po.ID, a1, permSet(t1), ""); err != nil {
		t.Fatal(err)
	}
	standIn(t, p, ctx, dep, a1)
	if _, _, err := p.ApprovePurchaseOrder(asFor(ctx, dep, a1), po.ID, dep, permSet(t1, t2), ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stand-in for the first signer on the second level: %v", err)
	}
	standIn(t, p, ctx, dep, a2)
	got, ap, err := p.ApprovePurchaseOrder(asFor(ctx, dep, a2), po.ID, dep, permSet(t2), "")
	if err != nil || !ap.Complete || got.Status != "Approved" {
		t.Fatalf("stand-in second level: %+v %v", ap, err)
	}
	if last := ap.Signed[len(ap.Signed)-1].By; last != dep+" for "+a2 {
		t.Fatalf("signature = %q", last)
	}

	// Invoice: the person who entered it cannot be signed for, and the
	// stand-in's signature reads "X for Y".
	var poID = po.ID
	if _, err := p.CreateGrn(ctx, vendorID, &poID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: itemID, Qty: 1, UnitPrice: 6_000_000}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	ap1, boss := mail("ap"), mail("boss")
	inv, err := p.CreateInvoice(ctx, vendorID, &poID, 6_000_000, "", nil, nil, "", nil, InvoiceTax{}, ap1)
	if err != nil {
		t.Fatal(err)
	}
	standIn(t, p, ctx, dep, ap1)
	if _, err := p.ApproveInvoice(asFor(ctx, dep, ap1), inv.ID, dep, holdsAll); !errors.Is(err, ErrForbidden) {
		t.Fatalf("approving for the person who entered it: %v", err)
	}
	if _, err := p.ApproveInvoice(asFor(ctx, dep, boss), inv.ID, dep, holdsAll); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no record: %v", err)
	}
	standIn(t, p, ctx, dep, boss)
	done, err := p.ApproveInvoice(asFor(ctx, dep, boss), inv.ID, dep, holdsAll)
	if err != nil || done.ApprovedBy != dep+" for "+boss {
		t.Fatalf("invoice: %+v %v", done, err)
	}
}

func TestStandInOnADesk(t *testing.T) {
	ctx, f := deskTestPool(t)
	reqID, _, requester := f.newRequisition(ctx, 25_000_000)
	if _, err := f.p.OpenDeskChain(ctx, reqID, ChainRequisition, requester, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.ApplyDeskTransition(ctx, reqID, func(e *approvalchain.Engine, s approvalchain.State) (approvalchain.State, error) {
		return e.Submit(s, approvalchain.ActorWithRole(requester, "Clerk"))
	}); err != nil {
		t.Fatal(err)
	}
	qs, dep := mail("qs"), mail("dep")
	step := func(c context.Context, id, role string) error {
		_, err := f.p.ApplyDeskTransition(c, reqID, func(e *approvalchain.Engine, s approvalchain.State) (approvalchain.State, error) {
			return e.Advance(s, approvalchain.ActorWithRole(id, role), "")
		})
		return err
	}
	// No record: the combined name is refused.
	if err := step(asFor(ctx, dep, qs), dep+" for "+qs, "Project Manager"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no record: %v", err)
	}
	standIn(t, f.p, ctx, dep, qs)
	if err := step(asFor(ctx, dep, qs), dep+" for "+qs, "Project Manager"); err != nil {
		t.Fatalf("desk 1: %v", err)
	}
	// Neither person clears the next desk (the chain bars a repeat approver).
	for _, who := range []string{dep, qs} {
		if err := step(ctx, who, "Accounts Assistant"); err == nil {
			t.Fatalf("%s cleared a second desk", who)
		}
	}
	if err := step(ctx, mail("store"), "Accounts Assistant"); err != nil {
		t.Fatalf("someone else: %v", err)
	}
}

func TestWorkingDaysBetween(t *testing.T) {
	d := func(s string) time.Time { v, _ := time.Parse("2006-01-02", s); return v }
	cases := []struct {
		from, to string
		want     int
	}{
		{"2027-01-04", "2027-01-04", 0}, // Monday to Monday
		{"2027-01-04", "2027-01-06", 2},
		{"2027-01-08", "2027-01-11", 1}, // Friday to Monday
		{"2027-01-09", "2027-01-10", 0}, // a weekend
		{"2027-01-04", "2027-01-18", 10},
	}
	for _, c := range cases {
		if got := workingDaysBetween(d(c.from), d(c.to)); got != c.want {
			t.Errorf("%s..%s = %d, want %d", c.from, c.to, got, c.want)
		}
	}
}

func TestApprovalReminders(t *testing.T) {
	p, ctx := testProcurement(t)
	requester := mail("req")
	b, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 50_000_000, "Ops", requester)
	req, err := p.CreateRequisition(ctx, "Reminder test", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b.ID, "", requester)
	if err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM approval_reminders WHERE doc_id = $1`, req.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	notes := func() (n int) {
		_ = p.pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE event_type='approval.reminder' AND body LIKE '%'||$1||'%'`, req.DocNo).Scan(&n)
		return
	}
	status := func() (s string) {
		_ = p.pool.QueryRow(ctx, `SELECT status FROM requisitions WHERE id=$1`, req.ID).Scan(&s)
		return
	}
	before := status()
	put := func(k, v string) {
		if _, err := p.PutSupplierSettings(ctx, map[string]string{k: v}, "t@t.test"); err != nil {
			t.Fatal(err)
		}
	}
	// Age the requisition: ten days ago puts it well past both limits.
	age := func(days int) {
		if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET created_at = current_date - $2::int WHERE id = $1`, req.ID, days); err != nil {
			t.Fatal(err)
		}
	}
	age(14)

	// Off by default: nothing is written.
	put("reminders_enabled", "off")
	if _, err := p.RunApprovalReminders(ctx); err != nil || count() != 0 {
		t.Fatalf("off: %d %v", count(), err)
	}
	put("reminders_enabled", "on")

	// The waiting time is exposed.
	w, err := p.ListWaitingApprovals(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var found *WaitingApproval
	for i := range w {
		if w[i].ID == req.ID {
			found = &w[i]
		}
	}
	if found == nil || found.WaitingWorkingDays < 5 || found.RequiredPerm == "" || found.NextLevelPerm == "" {
		t.Fatalf("waiting = %+v", found)
	}

	// Two concurrent runners write each reminder once; a later run adds nothing.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = p.RunApprovalReminders(ctx) }()
	}
	wg.Wait()
	_, _ = p.RunApprovalReminders(ctx)
	if got := count(); got != 2 {
		t.Fatalf("reminder + escalation expected, got %d rows", got)
	}
	if notes() != 2 {
		t.Fatalf("in-app notices = %d", notes())
	}
	var esc string
	if err := p.pool.QueryRow(ctx, `SELECT audience_perm FROM approval_reminders WHERE doc_id=$1 AND level='escalation'`, req.ID).Scan(&esc); err != nil || esc != found.NextLevelPerm {
		t.Fatalf("escalation audience = %q (%v)", esc, err)
	}
	// Nothing was approved by it.
	if status() != before {
		t.Fatalf("status changed %q -> %q", before, status())
	}
	var signed int
	_ = p.pool.QueryRow(ctx, `SELECT count(*) FROM requisition_approvals WHERE requisition_id=$1`, req.ID).Scan(&signed)
	if signed != 0 {
		t.Fatalf("%d approvals appeared", signed)
	}

	// A fresh wait (below the first limit) writes nothing for another document.
	b2, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 50_000_000, "Ops", requester)
	young, _ := p.CreateRequisition(ctx, "Young", "Ops", requester, "Medium", "", nil, 10_000_000, "UGX", b2.ID, "", requester)
	_, _ = p.RunApprovalReminders(ctx)
	var n int
	_ = p.pool.QueryRow(ctx, `SELECT count(*) FROM approval_reminders WHERE doc_id=$1`, young.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("a new request was reminded about: %d", n)
	}
}
