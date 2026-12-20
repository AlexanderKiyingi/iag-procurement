package repo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Contract prices and limits (plan 3.1, migration 061). Requires TEST_DATABASE_URL.

type contractFixture struct {
	p        *Procurement
	ctx      context.Context
	vendorID string
	budgetID string
	item     string
	itemName string
	contract string
}

func newContractFixture(t *testing.T, value float64, currency string) contractFixture {
	t.Helper()
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(1_000_000_000)
	p.SetControls(Controls{EnforceContractLimits: true, ContractRemindDays: []int{60, 30}})
	f := contractFixture{p: p, ctx: ctx}
	v, err := p.CreateVendor(ctx, "CV "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	f.vendorID = v.ID
	b, err := p.CreateBudget(ctx, "CB-"+uuid.NewString(), "FYTEST", 10_000_000_000, uniqueDept(), "t")
	if err != nil {
		t.Fatal(err)
	}
	f.budgetID = b.ID
	f.itemName = "Cement " + uuid.NewString()[:6]
	it, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), f.itemName, "Works", "bag", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	f.item = it.ID
	day := func(s string) *time.Time { d, _ := time.Parse("2006-01-02", s); return &d }
	ct, err := p.CreateContract(ctx, f.vendorID, "Price list "+uuid.NewString()[:8], day("2020-01-01"), day("2099-12-31"), value, currency, "Active", 0, "", "t")
	if err != nil {
		t.Fatal(err)
	}
	f.contract = ct.ID
	return f
}

func (f contractFixture) line(t *testing.T, price, maxQty float64) *ContractLine {
	t.Helper()
	in := ContractLineInput{ItemID: &f.item, UnitPrice: &price}
	if maxQty > 0 {
		in.MaxQty = &maxQty
	}
	l, err := f.p.CreateContractLine(f.ctx, f.contract, in, "t")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (f contractFixture) order(currency string, qty, price float64) (*models.Po, error) {
	return f.p.CreatePurchaseOrder(f.ctx, f.vendorID, "Cement", currency, f.budgetID, "", nil,
		[]models.PoLine{{ItemID: f.item, Qty: qty, Price: price}}, "buyer", POContractLink{ContractID: f.contract})
}

func mustOrder(t *testing.T, f contractFixture, qty, price float64) *models.Po {
	t.Helper()
	po, err := f.order("UGX", qty, price)
	if err != nil {
		t.Fatalf("order %v×%v: %v", qty, price, err)
	}
	return po
}

func wantLimit(t *testing.T, err error, contains string) {
	t.Helper()
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), contains) {
		t.Fatalf("err = %v, want a conflict containing %q", err, contains)
	}
}

func TestContractLineCRUDAndOverlap(t *testing.T) {
	f := newContractFixture(t, 0, "UGX")
	l := f.line(t, 5000, 100)
	if l.ItemName != f.itemName || l.UnitPrice != 5000 || l.MaxQty == nil || *l.MaxQty != 100 {
		t.Fatalf("line = %+v", l)
	}
	// A second price for the same item over the same dates is refused.
	p2 := 4000.0
	if _, err := f.p.CreateContractLine(f.ctx, f.contract, ContractLineInput{ItemID: &f.item, UnitPrice: &p2}, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlap err = %v", err)
	}
	// Dated, non-overlapping prices are fine.
	from, to := "2020-01-01", "2020-12-31"
	if _, err := f.p.UpdateContractLine(f.ctx, f.contract, l.ID, ContractLineInput{ValidFrom: &from, ValidTo: &to}, "t"); err != nil {
		t.Fatal(err)
	}
	from2 := "2021-01-01"
	if _, err := f.p.CreateContractLine(f.ctx, f.contract, ContractLineInput{ItemID: &f.item, UnitPrice: &p2, ValidFrom: &from2}, "t"); err != nil {
		t.Fatalf("dated line: %v", err)
	}
	zero := 0.0
	got, err := f.p.UpdateContractLine(f.ctx, f.contract, l.ID, ContractLineInput{MaxQty: &zero}, "t")
	if err != nil || got.MaxQty != nil {
		t.Fatalf("clearing the limit: %+v %v", got, err)
	}
	neg := -1.0
	if _, err := f.p.UpdateContractLine(f.ctx, f.contract, l.ID, ContractLineInput{UnitPrice: &neg}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("negative price err = %v", err)
	}
	if _, err := f.p.CreateContractLine(f.ctx, f.contract, ContractLineInput{UnitPrice: &p2}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no item err = %v", err)
	}
	bad := uuid.NewString()
	if _, err := f.p.CreateContractLine(f.ctx, f.contract, ContractLineInput{ItemID: &bad, UnitPrice: &p2}, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unknown item err = %v", err)
	}
	lines, err := f.p.ListContractLines(f.ctx, f.contract)
	if err != nil || len(lines) != 2 {
		t.Fatalf("list = %d lines, %v", len(lines), err)
	}
	if err := f.p.DeleteContractLine(f.ctx, f.contract, l.ID, "t"); err != nil {
		t.Fatal(err)
	}
	if err := f.p.DeleteContractLine(f.ctx, f.contract, l.ID, "t"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete err = %v", err)
	}
	if _, err := f.p.ListContractLines(f.ctx, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown contract err = %v", err)
	}
}

func TestContractPriceIsFilledAndEnforced(t *testing.T) {
	f := newContractFixture(t, 0, "UGX") // no value: only prices apply
	f.line(t, 5000, 0)

	// A line left at 0 takes the agreed price.
	po := mustOrder(t, f, 10, 0)
	if po.Total != 50_000 || po.Items[0].Price != 5000 {
		t.Fatalf("filled order = total %v price %v", po.Total, po.Items[0].Price)
	}
	// At or below the agreed price is fine; above is refused, naming the item.
	mustOrder(t, f, 1, 5000)
	mustOrder(t, f, 1, 4000)
	_, err := f.order("UGX", 1, 5001)
	wantLimit(t, err, f.itemName)
	wantLimit(t, err, "agrees")

	// Editing an order's title never meets the limits, however it was priced.
	title := "Renamed"
	if _, err := f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, &title, nil, nil, nil, nil, nil, nil, "t"); err != nil {
		t.Fatalf("title edit: %v", err)
	}
	// Raising a line's price past the agreement is refused and changes nothing.
	up := []models.PoLine{{ItemID: f.item, Qty: 10, Price: 6000}}
	_, err = f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, nil, nil, nil, nil, nil, &up, nil, "t")
	wantLimit(t, err, "agrees")
	got, _ := f.p.GetPurchaseOrder(f.ctx, po.ID)
	if got.Total != 50_000 || got.Status != "Approved" {
		t.Fatalf("after a refused edit: total %v status %s", got.Total, got.Status)
	}
	// Lowering it is fine.
	down := []models.PoLine{{ItemID: f.item, Qty: 10, Price: 4500}}
	if got, err = f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, nil, nil, nil, nil, nil, &down, nil, "t"); err != nil || got.Total != 45_000 {
		t.Fatalf("lower price: %+v %v", got, err)
	}
}

func TestContractMaxQuantity(t *testing.T) {
	f := newContractFixture(t, 0, "UGX")
	f.line(t, 5000, 100)
	a := mustOrder(t, f, 60, 5000)
	_, err := f.order("UGX", 41, 5000)
	wantLimit(t, err, "allows 100.00")
	mustOrder(t, f, 40, 5000)
	// Cancelling the first gives its quantity back.
	cancelled := "Cancelled"
	if _, err := f.p.UpdatePurchaseOrder(f.ctx, a.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	mustOrder(t, f, 60, 5000)
	lines, _ := f.p.ListContractLines(f.ctx, f.contract)
	if lines[0].OrderedQty != 100 {
		t.Fatalf("orderedQty = %v, want 100", lines[0].OrderedQty)
	}
}

func TestContractValueLimitCountsLiveOrdersOnly(t *testing.T) {
	f := newContractFixture(t, 1_000_000, "UGX")
	a := mustOrder(t, f, 1, 600_000)
	_, err := f.order("UGX", 1, 500_000)
	wantLimit(t, err, "UGX 400000.00 left of 1000000.00")
	if n := countOrdersOnContract(t, f); n != 1 {
		t.Fatalf("%d orders on the contract after a refusal, want 1", n)
	}
	// Cancelling the first gives its value back; so does a rejected order.
	cancelled := "Cancelled"
	if _, err := f.p.UpdatePurchaseOrder(f.ctx, a.ID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	b := mustOrder(t, f, 1, 1_000_000)
	if _, err := f.p.pool.Exec(f.ctx, `UPDATE purchase_orders SET status = 'Rejected' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	mustOrder(t, f, 1, 1_000_000)
	// A contract with no value has no limit.
	free := newContractFixture(t, 0, "UGX")
	mustOrder(t, free, 1, 999_000_000)
	// Another currency is counted in base: 100 USD at 3,700 is UGX 370,000.
	usd := "X" + strings.ToUpper(uuid.NewString()[:5])
	fx := newContractFixture(t, 100, usd)
	if err := fx.p.UpsertFXRate(fx.ctx, usd, "", 3700, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.order(usd, 1, 60); err != nil {
		t.Fatal(err)
	}
	_, err = fx.order(usd, 1, 50)
	wantLimit(t, err, "left of 370000.00")
}

func countOrdersOnContract(t *testing.T, f contractFixture) (n int) {
	t.Helper()
	if err := f.p.pool.QueryRow(f.ctx, `SELECT COUNT(*) FROM purchase_orders WHERE contract_id::text = $1`, f.contract).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return
}

// Two orders cannot both take the last of a contract.
func TestContractValueIsHeldUnderLock(t *testing.T) {
	f := newContractFixture(t, 1_000_000, "UGX")
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, refused := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.order("UGX", 1, 300_000)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrConflict):
				refused++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 3 || refused != 5 {
		t.Fatalf("%d orders placed, %d refused; want 3 and 5", ok, refused)
	}
	if n := countOrdersOnContract(t, f); n != 3 {
		t.Fatalf("%d orders stored, want 3", n)
	}
}

// An order approved before the limits (or before the contract's value was
// lowered) keeps working: only an edit that adds value meets the limit.
func TestExistingOrderOverTheContractKeepsWorking(t *testing.T) {
	f := newContractFixture(t, 5_000_000, "UGX")
	po := mustOrder(t, f, 1, 1_000_000)
	// The contract's value is lowered below what is ordered; a price line
	// appears under the order's price.
	if _, err := f.p.pool.Exec(f.ctx, `UPDATE contracts SET value = 500000 WHERE id = $1`, f.contract); err != nil {
		t.Fatal(err)
	}
	f.line(t, 100_000, 0)

	title, date := "Renamed", time.Now().UTC().AddDate(0, 0, 30)
	dp := &date
	if got, err := f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, &title, nil, nil, &dp, nil, nil, nil, "t"); err != nil || got.Status != "Approved" {
		t.Fatalf("title and date: %+v %v", got, err)
	}
	// The lines re-sent as they were do not meet the price or the value.
	same := []models.PoLine{{ItemID: f.item, Qty: 1, Price: 1_000_000}}
	if got, err := f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, nil, nil, nil, nil, nil, &same, nil, "t"); err != nil || got.Status != "Approved" {
		t.Fatalf("same lines: %+v %v", got, err)
	}
	// Taking value away is fine, and the order is still approved.
	less := []models.PoLine{{ItemID: f.item, Qty: 1, Price: 900_000}}
	if got, err := f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, nil, nil, nil, nil, nil, &less, nil, "t"); err != nil {
		t.Fatalf("lower: %v", err)
	} else if got.Status != "Pending Approval" && got.Status != "Approved" {
		t.Fatalf("status %s", got.Status)
	}
	// Adding value is held to the limit.
	more := []models.PoLine{{ItemID: f.item, Qty: 1, Price: 950_000}}
	_, err := f.p.UpdatePurchaseOrder(f.ctx, po.ID, nil, nil, nil, nil, nil, nil, &more, nil, "t")
	wantLimit(t, err, "left of 500000.00")
	// Approving and receiving never re-check: a pending order over the limit
	// can still be approved.
	if _, err := f.p.pool.Exec(f.ctx, `UPDATE purchase_orders SET status = 'Pending Approval' WHERE id = $1`, po.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.p.ApprovePurchaseOrder(f.ctx, po.ID, "approver-"+uuid.NewString(), func(string) bool { return true }, ""); err != nil {
		t.Fatalf("approving an order over the contract: %v", err)
	}
	if got, _ := f.p.GetPurchaseOrder(f.ctx, po.ID); got.Status != "Approved" {
		t.Fatalf("status after approval = %s", got.Status)
	}
}

func TestContractOverrideNeedsReasonAndIsRecorded(t *testing.T) {
	f := newContractFixture(t, 1_000_000, "UGX")
	f.line(t, 5000, 0)
	// Without the reason (a caller without the permission never gets one in
	// the context) the order is refused.
	_, err := f.order("UGX", 1, 6000)
	wantLimit(t, err, "agrees")
	// With it, the order is placed, flagged, and the audit trail has it.
	octx := WithContractOverride(f.ctx, "  urgent: price list is a year old  ")
	po, err := f.p.CreatePurchaseOrder(octx, f.vendorID, "Cement", "UGX", f.budgetID, "", nil,
		[]models.PoLine{{ItemID: f.item, Qty: 1, Price: 6000}}, "boss@x", POContractLink{ContractID: f.contract})
	if err != nil {
		t.Fatal(err)
	}
	var reason, by string
	if err := f.p.pool.QueryRow(f.ctx, `SELECT contract_override_reason, contract_override_by FROM purchase_orders WHERE id = $1`, po.ID).Scan(&reason, &by); err != nil {
		t.Fatal(err)
	}
	if reason != "urgent: price list is a year old" || by != "boss@x" {
		t.Fatalf("override stored as %q by %q", reason, by)
	}
	var audit string
	if err := f.p.pool.QueryRow(f.ctx, `SELECT detail FROM audit_entries WHERE target = $1 AND action = 'po.contract_override'`, po.ID).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(audit, "price list is a year old") || !strings.Contains(audit, "agrees") {
		t.Fatalf("audit = %q", audit)
	}
	// The override does not strand the order: it is approved and takes the
	// contract's value like any other.
	if po.Status != "Approved" {
		t.Fatalf("status = %s", po.Status)
	}
	_, err = f.order("UGX", 1, 995_000)
	wantLimit(t, err, "left of 1000000.00")
}

func TestContractLimitsOffOnlyWarn(t *testing.T) {
	f := newContractFixture(t, 100_000, "UGX")
	f.p.SetControls(Controls{})
	f.line(t, 5000, 0)
	po, err := f.order("UGX", 1, 600_000)
	if err != nil {
		t.Fatalf("with the rule off: %v", err)
	}
	if len(po.Warnings) != 2 || !strings.Contains(strings.Join(po.Warnings, " "), "agrees") || !strings.Contains(strings.Join(po.Warnings, " "), "left of") {
		t.Fatalf("warnings = %v", po.Warnings)
	}
}

func TestOffContractOrderWarnsAndLinkingIsChecked(t *testing.T) {
	f := newContractFixture(t, 1_000_000, "UGX")
	f.line(t, 5000, 0)
	// Not placed against the contract: a warning, and an audit row for the report.
	po, err := f.p.CreatePurchaseOrder(f.ctx, f.vendorID, "Cement", "UGX", f.budgetID, "", nil,
		[]models.PoLine{{ItemID: f.item, Qty: 200, Price: 5000}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if len(po.Warnings) != 1 || !strings.Contains(po.Warnings[0], f.itemName) {
		t.Fatalf("warnings = %v", po.Warnings)
	}
	var audit string
	if err := f.p.pool.QueryRow(f.ctx, `SELECT detail FROM audit_entries WHERE target = $1 AND action = 'po.off_contract'`, po.ID).Scan(&audit); err != nil || !strings.Contains(audit, f.itemName) {
		t.Fatalf("audit = %q, %v", audit, err)
	}
	// An order on the contract does not warn.
	if on := mustOrder(t, f, 1, 5000); len(on.Warnings) != 0 {
		t.Fatalf("on-contract warnings = %v", on.Warnings)
	}
	// Putting the off-contract order on the contract counts its value: 1,000,000
	// is the whole contract and 5,000 is taken.
	_, err = f.p.LinkPOContract(f.ctx, po.ID, POContractLink{ContractID: f.contract}, "t")
	wantLimit(t, err, "left of 1000000.00")
	got, _ := f.p.GetPurchaseOrder(f.ctx, po.ID)
	if got.ContractID != "" {
		t.Fatalf("a refused link was stored: %q", got.ContractID)
	}
}

func TestAwardAgainstAContract(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetControls(Controls{EnforceContractLimits: true})
	tf := tenderSetup(t, p, ctx, 1)
	day := func(s string) *time.Time { d, _ := time.Parse("2006-01-02", s); return &d }
	ct, err := p.CreateContract(ctx, tf.vendors[0], "Chairs", day("2020-01-01"), day("2099-12-31"), 1500, "UGX", "Active", 0, "", "t")
	if err != nil {
		t.Fatal(err)
	}
	unsealed := false
	r, err := p.CreateRfq(ctx, RfqInput{Title: "Chairs", RequisitionID: tf.reqID, Invited: tf.vendors, Sealed: &unsealed,
		Lines: []RfqLineInput{{ItemID: tf.items[0], Description: "Chair", Qty: 10}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	q, err := p.CreateRfqQuote(ctx, r.ID, QuoteInput{VendorID: tf.vendors[0], Currency: "UGX", Lines: []QuoteLineInput{{RfqLineID: r.Lines[0].ID, UnitPrice: 200}}}, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	// 2,000 against a contract of 1,500: refused, and the tender stays open.
	actx := WithAwardOptions(ctx, AwardOptions{ContractID: ct.ID})
	if _, err := p.AwardRfq(actx, r.ID, q.ID, "", "only bidder", "", nil, "buyer"); !errors.Is(err, ErrConflict) {
		t.Fatalf("award over the contract: %v", err)
	}
	if got, _ := p.GetRfq(ctx, r.ID); got.Status == "Awarded" {
		t.Fatal("a refused award marked the tender awarded")
	}
	if _, err := p.pool.Exec(ctx, `UPDATE contracts SET value = 2500 WHERE id = $1`, ct.ID); err != nil {
		t.Fatal(err)
	}
	po, err := p.AwardRfq(actx, r.ID, q.ID, "", "only bidder", "", nil, "buyer")
	if err != nil || po.ContractID != ct.ID {
		t.Fatalf("award: %+v %v", po, err)
	}
}

func TestContractEndReminders(t *testing.T) {
	f := newContractFixture(t, 0, "UGX")
	now := time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)
	end := func(days int) {
		d := now.AddDate(0, 0, days)
		if _, err := f.p.pool.Exec(f.ctx, `UPDATE contracts SET end_date = $2 WHERE id = $1`, f.contract, d); err != nil {
			t.Fatal(err)
		}
	}
	notes := func() (n int) {
		if err := f.p.pool.QueryRow(f.ctx, `SELECT COUNT(*) FROM notifications WHERE event_type = 'contract.ending' AND title LIKE '%' || (SELECT doc_no FROM contracts WHERE id = $1) || '%'`, f.contract).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	run := func(at time.Time) {
		if _, err := f.p.RemindContractsEnding(f.ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	end(70)
	run(now)
	if notes() != 0 {
		t.Fatal("reminded at 70 days")
	}
	end(55)
	run(now)
	run(now)
	run(now.Add(6 * time.Hour))
	if notes() != 1 {
		t.Fatalf("%d reminders at 55 days after three runs, want 1", notes())
	}
	// Two copies of the service running together raise one.
	end(25)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); run(now) }()
	}
	wg.Wait()
	if notes() != 2 {
		t.Fatalf("%d reminders after the 30-day mark, want 2", notes())
	}
	// A contract first seen at 20 days gets the 30-day reminder only.
	g := newContractFixture(t, 0, "UGX")
	if _, err := g.p.pool.Exec(g.ctx, `UPDATE contracts SET end_date = $2 WHERE id = $1`, g.contract, now.AddDate(0, 0, 20)); err != nil {
		t.Fatal(err)
	}
	run(now)
	var n int
	if err := g.p.pool.QueryRow(g.ctx, `SELECT COUNT(*) FROM contract_reminders WHERE contract_id = $1`, g.contract).Scan(&n); err != nil || n != 1 {
		t.Fatalf("reminders for a late-seen contract = %d, %v", n, err)
	}
	// A contract no longer in force is left alone, and an extended one is told again.
	if _, err := f.p.pool.Exec(f.ctx, `UPDATE contracts SET status = 'Terminated' WHERE id = $1`, f.contract); err != nil {
		t.Fatal(err)
	}
	end(10)
	run(now)
	if notes() != 2 {
		t.Fatalf("a terminated contract was reminded: %d", notes())
	}
	if _, err := f.p.pool.Exec(f.ctx, `UPDATE contracts SET status = 'Active' WHERE id = $1`, f.contract); err != nil {
		t.Fatal(err)
	}
	run(now)
	if notes() != 3 {
		t.Fatalf("an extended and reopened contract: %d reminders, want 3", notes())
	}
}
