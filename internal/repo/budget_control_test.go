package repo

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
)

func budgetControlPool(t *testing.T) (*pgxpool.Pool, *Procurement) {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the budget control integration tests")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	p := NewProcurement(pool)
	p.SetApprovalThreshold(1_000_000)
	return pool, p
}

func insertFINEnvelope(t *testing.T, pool *pgxpool.Pool, entity, period, account, dept string, allocated float64, closed bool) string {
	t.Helper()
	var id string
	code := "FIN:" + entity + ":" + period + ":" + account + ":" + dept
	err := pool.QueryRow(context.Background(), `
		INSERT INTO budgets (code, period, allocated, finance_allocated, remaining, dept, account_code, entity_id, period_closed_at)
		VALUES ($1, $2, $3, $3, $3, $4, $5, $6, CASE WHEN $7 THEN NOW() END) RETURNING id::text`,
		code, period, allocated, dept, account, entity, closed).Scan(&id)
	if err != nil {
		t.Fatalf("insert envelope %s: %v", code, err)
	}
	return id
}

func monthOffset(n int) string {
	now := time.Now().UTC()
	return time.Date(now.Year(), now.Month()+time.Month(n), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
}

// The picker matches the account, prefers this month, never picks a future
// month or a closed envelope, and breaks ties by headroom rather than UUID.
func TestResolveBudgetForDeptAccount(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	entity := uuid.NewString()
	dept := "D" + strings.ToUpper(uuid.NewString()[:6])
	cur, prev, next := monthOffset(0), monthOffset(-1), monthOffset(1)

	curA := insertFINEnvelope(t, pool, entity, cur, "5000", dept, 100, false)
	curB := insertFINEnvelope(t, pool, entity, cur, "6100", dept, 500, false)
	insertFINEnvelope(t, pool, entity, next, "5000", dept, 9_000_000, false)
	prevC := insertFINEnvelope(t, pool, entity, prev, "7000", dept, 50, false)
	insertFINEnvelope(t, pool, entity, cur, "8000", dept, 9_000_000, true) // closed

	t.Setenv("PROCUREMENT_DEFAULT_BUDGET_ACCOUNT", "")
	if got, err := p.ResolveBudgetForDeptAccount(ctx, dept, "5000"); err != nil || got != curA {
		t.Fatalf("account 5000: got %q %v, want this month's 5000 envelope %q", got, err, curA)
	}
	if got, err := p.ResolveBudgetForDeptAccount(ctx, dept, ""); err != nil || got != curB {
		t.Fatalf("no account: got %q %v, want most headroom this month %q", got, err, curB)
	}
	t.Setenv("PROCUREMENT_DEFAULT_BUDGET_ACCOUNT", "5000")
	if got, err := p.ResolveBudgetForDept(ctx, dept); err != nil || got != curA {
		t.Fatalf("default account: got %q %v, want %q", got, err, curA)
	}
	// Named account with only an older envelope beats this month's other accounts.
	if got, err := p.ResolveBudgetForDeptAccount(ctx, dept, "7000"); err != nil || got != prevC {
		t.Fatalf("account 7000: got %q %v, want last month's %q", got, err, prevC)
	}

	// A dept with only a future and a closed envelope has no budget.
	dept2 := "E" + strings.ToUpper(uuid.NewString()[:6])
	insertFINEnvelope(t, pool, entity, next, "5000", dept2, 100, false)
	insertFINEnvelope(t, pool, entity, cur, "5000", dept2, 100, true)
	t.Setenv("PROCUREMENT_DEFAULT_BUDGET_ID", "")
	if _, err := p.ResolveBudgetForDept(ctx, dept2); !errors.Is(err, ErrNoBudget) {
		t.Fatalf("future/closed only: want ErrNoBudget, got %v", err)
	}
}

// A non-base requisition with no rate is refused; once a rate exists the
// reservation uses it and is frozen, so a rate change before rejection still
// releases exactly what was reserved.
func TestRequisitionFXIsFrozenAtApproval(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	cur := "X" + strings.ToUpper(uuid.NewString()[:7]) // unique fake currency per run
	fxDept := "FX" + uuid.NewString()[:6]
	budgetID := insertFINEnvelope(t, pool, uuid.NewString(), monthOffset(0), "5000", fxDept, 1_000_000, false)
	requester, approver := "req-"+uuid.NewString(), "app-"+uuid.NewString()
	all := func(string) bool { return true }

	req, err := p.CreateRequisition(ctx, "FX req", fxDept, requester, "Medium", "", nil, 10, cur, budgetID, "", requester)
	if err != nil {
		t.Fatalf("requisition: %v", err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, approver, all, ""); !errors.Is(err, ErrNoFXRate) {
		t.Fatalf("no rate: want ErrNoFXRate, got %v", err)
	}
	if err := p.UpsertFXRate(ctx, cur, "", 3700, time.Now().AddDate(0, 0, -1)); err != nil {
		t.Fatalf("rate: %v", err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, approver, all, ""); err != nil {
		t.Fatalf("approve with rate: %v", err)
	}
	var pre float64
	if err := pool.QueryRow(ctx, `SELECT pre_committed FROM budgets WHERE id = $1`, budgetID).Scan(&pre); err != nil {
		t.Fatal(err)
	}
	if math.Abs(pre-37000) > 0.01 {
		t.Fatalf("pre_committed: want 37000, got %.2f", pre)
	}
	// Rate moves before the rejection; the release must still be 37000.
	if err := p.UpsertFXRate(ctx, cur, "", 4000, time.Now()); err != nil {
		t.Fatalf("rate 2: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE budgets SET pre_committed = pre_committed + 5000 WHERE id = $1`, budgetID); err != nil {
		t.Fatal(err) // someone else's reservation, which must survive
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.applyBudgetCommitment(ctx, tx, req.ID, "rejected", true, false, budgetID, money(10)); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT pre_committed FROM budgets WHERE id = $1`, budgetID).Scan(&pre); err != nil {
		t.Fatal(err)
	}
	if math.Abs(pre-5000) > 0.01 {
		t.Fatalf("after release: want the other 5000 to remain, got %.2f", pre)
	}
}

// Without an envelope the approval is refused unless the flag relaxes it, and
// a closed envelope always refuses new reservations.
func TestReservationNeedsOpenEnvelope(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	try := func(budgetID string) error {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		return p.applyBudgetCommitment(ctx, tx, uuid.NewString(), "approved", false, false, budgetID, money(10))
	}
	t.Setenv("PROCUREMENT_REQUIRE_BUDGET", "")
	if err := try(""); !errors.Is(err, ErrNoBudgetEnvelope) {
		t.Fatalf("no budget: want ErrNoBudgetEnvelope, got %v", err)
	}
	if err := try(uuid.NewString()); !errors.Is(err, ErrNoBudgetEnvelope) {
		t.Fatalf("missing budget: want ErrNoBudgetEnvelope, got %v", err)
	}
	t.Setenv("PROCUREMENT_REQUIRE_BUDGET", "false")
	if err := try(""); err != nil {
		t.Fatalf("flag off: want skip, got %v", err)
	}
	closed := insertFINEnvelope(t, pool, uuid.NewString(), monthOffset(-1), "5000", "CL"+uuid.NewString()[:6], 1000, true)
	if err := try(closed); !errors.Is(err, ErrBudgetClosed) {
		t.Fatalf("closed: want ErrBudgetClosed, got %v", err)
	}
}

// Carry adds to next month's approved plan, and a later plan update keeps the
// carry; a replayed or older plan event changes nothing.
func TestCarryAndFinanceMirrorCompose(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	entity := uuid.NewString()
	dept := "CY" + strings.ToUpper(uuid.NewString()[:6])
	p1, p2 := "2031-01", "2031-02"
	code1 := "FIN:" + entity + ":" + p1 + ":5000:" + dept
	code2 := "FIN:" + entity + ":" + p2 + ":5000:" + dept

	mirror := func(code, period string, amount float64, version int64) error {
		_, err := p.UpsertBudgetFromFinance(ctx, FinancePlanLine{
			Code: code, Period: period, Amount: money(amount), Dept: dept, Account: "5000", EntityID: entity, Version: version,
		})
		return err
	}
	if err := mirror(code1, p1, 1000, 1); err != nil {
		t.Fatalf("mirror jan: %v", err)
	}
	if err := mirror(code2, p2, 500, 1); err != nil {
		t.Fatalf("mirror feb: %v", err)
	}
	var janID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM budgets WHERE code = $1`, code1).Scan(&janID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE budgets SET spent = 300, remaining = 700 WHERE id = $1`, janID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CloseBudgetPeriod(ctx, "carry", BudgetCloseFilter{BudgetID: janID}, "test"); err != nil {
		t.Fatalf("carry: %v", err)
	}
	read := func() (alloc, plan, carried float64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT allocated, finance_allocated, carried_in FROM budgets WHERE code = $1`, code2).
			Scan(&alloc, &plan, &carried); err != nil {
			t.Fatal(err)
		}
		return
	}
	if a, pl, c := read(); a != 1200 || pl != 500 || c != 700 {
		t.Fatalf("after carry: want allocated 1200 (500 plan + 700 carry), got allocated=%.0f plan=%.0f carried=%.0f", a, pl, c)
	}
	if err := mirror(code2, p2, 800, 2); err != nil {
		t.Fatalf("mirror feb v2: %v", err)
	}
	if a, pl, c := read(); a != 1500 || pl != 800 || c != 700 {
		t.Fatalf("after plan update: want allocated 1500, got allocated=%.0f plan=%.0f carried=%.0f", a, pl, c)
	}
	if err := mirror(code2, p2, 500, 1); !errors.Is(err, ErrStaleFinanceBudget) {
		t.Fatalf("replayed v1: want ErrStaleFinanceBudget, got %v", err)
	}
	if a, _, _ := read(); a != 1500 {
		t.Fatalf("stale event changed allocation to %.0f", a)
	}
}
