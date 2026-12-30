package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func approveReq(t *testing.T, p *Procurement, ctx context.Context, dept, budgetID string, total float64) (string, error) {
	t.Helper()
	req, err := p.CreateRequisition(ctx, "Req", dept, "req-"+uuid.NewString(), "Medium", "", nil, total, "", budgetID, "", "req")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = p.ApproveRequisitionTier(ctx, req.ID, "approver-"+uuid.NewString(), func(string) bool { return true }, "")
	return req.ID, err
}

func overrunFor(t *testing.T, p *Procurement, ctx context.Context, docID string) (level, basis string, overBy float64, found bool) {
	t.Helper()
	err := p.pool.QueryRow(ctx, `
		SELECT level, basis, over_by FROM budget_overruns WHERE doc_id = $1 ORDER BY id DESC LIMIT 1`, docID,
	).Scan(&level, &basis, &overBy)
	if err != nil {
		return "", "", 0, false
	}
	return level, basis, overBy, true
}

func exceededAlerts(t *testing.T, p *Procurement, ctx context.Context, budgetID string) int {
	t.Helper()
	var n int
	if err := p.pool.QueryRow(ctx, `
		SELECT count(*) FROM budget_alert_emails WHERE event_type = 'budget.exceeded' AND budget_id = $1`, budgetID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func finLine(t *testing.T, p *Procurement, ctx context.Context, entity, period, account, dept string, amount int64) string {
	t.Helper()
	b, err := p.UpsertBudgetFromFinance(ctx, FinancePlanLine{
		Code: "FIN:" + entity + ":" + period + ":" + account + ":" + dept, Period: period,
		Amount: decimal.NewFromInt(amount), Dept: dept, Account: account, EntityID: entity, Version: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.ID
}

func setControl(t *testing.T, p *Procurement, ctx context.Context, c FinanceBudgetControl) {
	t.Helper()
	if err := p.ApplyFinanceBudgetControl(ctx, c); err != nil {
		t.Fatalf("apply control %+v: %v", c, err)
	}
	// A budget with no entity (every local budget) matches any entity's
	// entity-wide control, so a control left behind steers later runs' budgets
	// on the same database (hard stop at 5% refused TestWarnByDefault's
	// overspend). Remove the test's controls when it ends.
	t.Cleanup(func() {
		_, _ = p.pool.Exec(context.Background(), `DELETE FROM budget_controls WHERE entity_id = $1`, c.EntityID)
	})
}

// With no Finance control the built-in default is warn: the overspend goes
// through, is recorded and the budget holder is alerted.
func TestWarnByDefaultAllowsAndRecords(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "")
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	id, err := approveReq(t, p, ctx, dept, b.ID, 1200)
	if err != nil {
		t.Fatalf("warn should allow: %v", err)
	}
	if s := readStages(t, p, ctx, b.ID); s.pre != 1200 || s.remaining != -200 {
		t.Fatalf("stages %+v", s)
	}
	level, basis, over, ok := overrunFor(t, p, ctx, id)
	if !ok || level != "warn" || basis != "line" || over != 200 {
		t.Fatalf("overrun %v %s %s %.2f", ok, level, basis, over)
	}
	if n := exceededAlerts(t, p, ctx, b.ID); n != 1 {
		t.Fatalf("alerts = %d", n)
	}
	rows, err := p.ListBudgetOverruns(ctx, "", func(d string) bool { return d == dept }, 0)
	if err != nil || len(rows) != 1 || rows[0].OverBy != "200.00" || !rows[0].Holding || rows[0].DocNo == "" {
		t.Fatalf("list: %+v %v", rows, err)
	}
	// Within budget: nothing recorded.
	b2, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1000, dept, "t")
	id2, err := approveReq(t, p, ctx, dept, b2.ID, 400)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := overrunFor(t, p, ctx, id2); ok {
		t.Fatal("within budget recorded an overrun")
	}
}

// Off records the overspend but alerts nobody.
func TestOffRecordsWithoutAlert(t *testing.T) {
	p, ctx := testProcurement(t)
	dept := uniqueDept()
	setControl(t, p, ctx, FinanceBudgetControl{Dept: dept, Level: "off", Version: 1})
	b, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 100, dept, "t")
	id, err := approveReq(t, p, ctx, dept, b.ID, 150)
	if err != nil {
		t.Fatal(err)
	}
	if level, _, over, ok := overrunFor(t, p, ctx, id); !ok || level != "off" || over != 50 {
		t.Fatalf("overrun %v %s %.2f", ok, level, over)
	}
	if n := exceededAlerts(t, p, ctx, b.ID); n != 0 {
		t.Fatalf("alerts = %d", n)
	}
}

// A department hard stop pools the month's Finance lines and lets through an
// overspend up to the tolerance (the larger of % of the pool and the amount).
func TestHardStopPoolsDepartmentWithTolerance(t *testing.T) {
	p, ctx := testProcurement(t)
	dept, entity, period := uniqueDept(), uuid.NewString(), "2031-03"
	l5000 := finLine(t, p, ctx, entity, period, "5000", dept, 1000)
	l5100 := finLine(t, p, ctx, entity, period, "5100", dept, 500)
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, Level: "hard",
		TolerancePct: decimal.NewFromInt(10), ToleranceAmount: decimal.NewFromInt(50), Version: 3})

	// 1300 on a 1000 line fits the 1500 department total: not over at all.
	id, err := approveReq(t, p, ctx, dept, l5000, 1300)
	if err != nil {
		t.Fatalf("pooled request refused: %v", err)
	}
	if _, _, _, ok := overrunFor(t, p, ctx, id); ok {
		t.Fatal("pooled request recorded as over")
	}
	// 300 more leaves the department 100 over: within 150 (10% of 1500).
	id, err = approveReq(t, p, ctx, dept, l5100, 300)
	if err != nil {
		t.Fatalf("within tolerance refused: %v", err)
	}
	if level, basis, over, ok := overrunFor(t, p, ctx, id); !ok || level != "hard" || basis != "department" || over != 100 {
		t.Fatalf("overrun %v %s %s %.2f", ok, level, basis, over)
	}
	if n := exceededAlerts(t, p, ctx, l5100); n != 1 {
		t.Fatalf("alerts = %d", n)
	}
	// Another 100 would be 200 over: refused, nothing reserved.
	before := readStages(t, p, ctx, l5100)
	if _, err := approveReq(t, p, ctx, dept, l5100, 100); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("past tolerance: %v", err)
	}
	if after := readStages(t, p, ctx, l5100); after != before {
		t.Fatalf("refusal reserved: %+v -> %+v", before, after)
	}
}

// An account control checks that one line, not the department total.
func TestAccountControlChecksTheLineOnly(t *testing.T) {
	p, ctx := testProcurement(t)
	dept, entity, period := uniqueDept(), uuid.NewString(), "2031-04"
	finLine(t, p, ctx, entity, period, "5000", dept, 1000)
	l5100 := finLine(t, p, ctx, entity, period, "5100", dept, 100)
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, Level: "warn", Version: 1})
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, AccountCode: "5100", Level: "hard", Version: 2})
	if _, err := approveReq(t, p, ctx, dept, l5100, 150); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("account hard stop: %v", err)
	}
	// Removing the account control falls back to the department's warn (pooled).
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, AccountCode: "5100", Removed: true, Version: 4})
	id, err := approveReq(t, p, ctx, dept, l5100, 150)
	if err != nil {
		t.Fatalf("after removal: %v", err)
	}
	if _, _, _, ok := overrunFor(t, p, ctx, id); ok {
		t.Fatal("pooled department warn should not be over (1100 total)")
	}
}

// Late or replayed control events change nothing; a removal is not undone by
// an older "set".
func TestControlEventsAreVersioned(t *testing.T) {
	p, ctx := testProcurement(t)
	dept, entity := uniqueDept(), uuid.NewString()
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, Level: "hard", Version: 5})
	err := p.ApplyFinanceBudgetControl(ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, Level: "off", Version: 4})
	if !errors.Is(err, ErrStaleFinanceBudget) {
		t.Fatalf("older set: %v", err)
	}
	c, err := resolveBudgetControl(ctx, p.pool, entity, dept, "")
	if err != nil || c.Level != "hard" || c.Source != "finance" {
		t.Fatalf("resolved %+v %v", c, err)
	}
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, Removed: true, Version: 7})
	if err := p.ApplyFinanceBudgetControl(ctx, FinanceBudgetControl{EntityID: entity, Dept: dept, Level: "hard", Version: 6}); !errors.Is(err, ErrStaleFinanceBudget) {
		t.Fatalf("set older than removal: %v", err)
	}
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "off")
	if c, _ := resolveBudgetControl(ctx, p.pool, entity, dept, ""); c.Source != "default" || c.Level != "off" {
		t.Fatalf("after removal %+v", c)
	}
	// A Finance-wide default applies to a department without its own.
	setControl(t, p, ctx, FinanceBudgetControl{EntityID: entity, Level: "hard", TolerancePct: decimal.NewFromInt(5), Version: 8})
	if c, _ := resolveBudgetControl(ctx, p.pool, entity, dept, "5000"); c.Level != "hard" || c.Dept != "" || !c.TolerancePct.Equal(decimal.NewFromInt(5)) {
		t.Fatalf("entity default %+v", c)
	}
	if err := p.ApplyFinanceBudgetControl(ctx, FinanceBudgetControl{EntityID: entity, AccountCode: "5000", Level: "hard", Version: 9}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("account without department: %v", err)
	}
}

func TestBudgetControlTolerance(t *testing.T) {
	c := BudgetControl{TolerancePct: decimal.NewFromInt(10), ToleranceAmount: decimal.NewFromInt(50)}
	if got := c.tolerance(decimal.NewFromInt(1500)); !got.Equal(decimal.NewFromInt(150)) {
		t.Fatalf("pct wins: %s", got)
	}
	if got := c.tolerance(decimal.NewFromInt(100)); !got.Equal(decimal.NewFromInt(50)) {
		t.Fatalf("amount wins: %s", got)
	}
	if got := (BudgetControl{}).tolerance(decimal.NewFromInt(100)); !got.IsZero() {
		t.Fatalf("none: %s", got)
	}
	for in, want := range map[string]string{"HARD": "hard", "block": "hard", "Warn": "warn", "off": "off"} {
		if got, ok := NormalizeBudgetLevel(in); !ok || got != want {
			t.Fatalf("%s -> %s %v", in, got, ok)
		}
	}
	if _, ok := NormalizeBudgetLevel("maybe"); ok {
		t.Fatal("maybe accepted")
	}
}
