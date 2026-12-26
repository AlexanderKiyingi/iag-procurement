package repo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/notifications"
	"iag-procurement/backend/internal/notifyclient"
)

// insertDecimalEnvelope creates an open envelope with an exact allocation.
func insertDecimalEnvelope(t *testing.T, pool *pgxpool.Pool, dept, allocated string) (id, code string) {
	t.Helper()
	code = "DEC-" + uuid.NewString()
	err := pool.QueryRow(context.Background(), `
		INSERT INTO budgets (code, period, allocated, remaining, dept)
		VALUES ($1, $2, $3, $3, $4) RETURNING id::text`,
		code, monthOffset(0), decimal.RequireFromString(allocated), dept).Scan(&id)
	if err != nil {
		t.Fatalf("insert envelope: %v", err)
	}
	return id, code
}

func reserve(t *testing.T, pool *pgxpool.Pool, p *Procurement, budgetID, amount string) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := p.applyBudgetCommitment(ctx, tx, uuid.NewString(), "approved", false, false, budgetID, decimal.RequireFromString(amount)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func envelopeStages(t *testing.T, pool *pgxpool.Pool, id string) (pre, committed, remaining decimal.Decimal) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT pre_committed, committed, remaining FROM budgets WHERE id = $1`, id,
	).Scan(&pre, &committed, &remaining); err != nil {
		t.Fatal(err)
	}
	return
}

// Three reservations of 0.1 fill an envelope of 0.3 exactly (in float64,
// 0.1+0.1+0.1 is 0.30000000000000004), and a further 0.01 is refused: the gate
// is exact, with no epsilon either way.
func TestBudgetLedgerIsExactDecimal(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "hard") // written for a hard stop
	pool, p := budgetControlPool(t)
	t.Setenv("BUDGET_ALERT_THRESHOLDS", "")

	id, _ := insertDecimalEnvelope(t, pool, uniqueDept(), "0.3")
	for i := 0; i < 3; i++ {
		if err := reserve(t, pool, p, id, "0.1"); err != nil {
			t.Fatalf("reservation %d of 0.1 against 0.3: %v", i+1, err)
		}
	}
	pre, _, remaining := envelopeStages(t, pool, id)
	if !pre.Equal(decimal.RequireFromString("0.3")) || !remaining.IsZero() {
		t.Fatalf("after 3 x 0.1: pre_committed=%s remaining=%s, want 0.3 and 0", pre, remaining)
	}
	if err := reserve(t, pool, p, id, "0.01"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("0.01 over a full envelope: want refusal, got %v", err)
	}

	// The same holds for a single document overshooting by one cent, and for a
	// PO's firm encumbrance.
	id2, _ := insertDecimalEnvelope(t, pool, uniqueDept(), "0.3")
	if err := reserve(t, pool, p, id2, "0.31"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("0.31 against 0.3: want refusal, got %v", err)
	}
	// The old float gate let anything up to 0.005 over through.
	if err := reserve(t, pool, p, id2, "0.301"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("0.301 against 0.3: want refusal, got %v", err)
	}
	id3, _ := insertDecimalEnvelope(t, pool, uniqueDept(), "0.3")
	ctx := context.Background()
	for i, amt := range []string{"0.1", "0.1", "0.1", "0.01"} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = p.applyPOEncumbrance(ctx, tx, uuid.NewString(), id3, "", decimal.RequireFromString(amt))
		if i < 3 {
			if err != nil {
				t.Fatalf("PO %d of 0.1 against 0.3: %v", i+1, err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("PO 0.01 over a full envelope: want refusal, got %v", err)
		}
		_ = tx.Rollback(ctx)
	}
	_, committed, remaining := envelopeStages(t, pool, id3)
	if !committed.Equal(decimal.RequireFromString("0.3")) || !remaining.IsZero() {
		t.Fatalf("after 3 POs of 0.1: committed=%s remaining=%s", committed, remaining)
	}
}

// fakeDispatcher records dispatches; failFor makes the listed recipients fail.
type fakeDispatcher struct {
	mu      sync.Mutex
	reqs    []notifyclient.DispatchRequest
	failFor map[string]bool
}

func (f *fakeDispatcher) Dispatch(_ context.Context, req notifyclient.DispatchRequest) (*notifyclient.DispatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.failFor[req.Recipient] {
		return nil, errors.New("simulated outage")
	}
	return &notifyclient.DispatchResult{Status: "queued"}, nil
}

func (f *fakeDispatcher) forEvent(eventID string) []notifyclient.DispatchRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []notifyclient.DispatchRequest
	for _, r := range f.reqs {
		if r.EventID == eventID {
			out = append(out, r)
		}
	}
	return out
}

type alertEmailRow struct {
	id             int64
	notificationID int64
	status         string
	attempts       int
	recipients     string
	lastError      string
	due            bool
}

func alertEmailsFor(t *testing.T, pool *pgxpool.Pool, budgetID, eventType string) []alertEmailRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT id, COALESCE(notification_id, 0), status, attempts, recipients, last_error, next_attempt_at <= NOW()
		FROM budget_alert_emails WHERE budget_id = $1 AND event_type = $2 ORDER BY id`, budgetID, eventType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []alertEmailRow
	for rows.Next() {
		var r alertEmailRow
		if err := rows.Scan(&r.id, &r.notificationID, &r.status, &r.attempts, &r.recipients, &r.lastError, &r.due); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func eventIDFor(id int64) string {
	return "procurement.budget_alert." + decimal.NewFromInt(id).String()
}

// A threshold crossing writes one in-app row and one pending email in the
// ledger transaction; the dispatcher sends it after commit to the global and
// department lists, marks it sent, and writes no second in-app row. A failed
// dispatch stays pending for a later retry, and a department with nobody
// configured is skipped.
func TestBudgetAlertEmailPendingToSent(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	t.Setenv("BUDGET_ALERT_THRESHOLDS", "80")
	dept := uniqueDept()
	t.Setenv("BUDGET_ALERT_EMAILS", "finance@x.test")
	t.Setenv(notifications.BudgetAlertDeptEnvKey(dept), "lead@x.test")

	id, code := insertDecimalEnvelope(t, pool, dept, "100")
	if err := reserve(t, pool, p, id, "85"); err != nil {
		t.Fatal(err)
	}
	pending := alertEmailsFor(t, pool, id, "budget.threshold")
	if len(pending) != 1 || pending[0].status != "pending" || pending[0].notificationID == 0 {
		t.Fatalf("after crossing 80%%: want one pending email linked to an in-app row, got %+v", pending)
	}

	fake := &fakeDispatcher{}
	svc := notifications.NewService(notifications.NewStore(pool), fake)
	if _, err := svc.DispatchBudgetAlertEmails(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	got := alertEmailsFor(t, pool, id, "budget.threshold")
	if len(got) != 1 || got[0].status != "sent" || got[0].recipients != "finance@x.test,lead@x.test" {
		t.Fatalf("after dispatch: %+v", got)
	}
	reqs := fake.forEvent(eventIDFor(got[0].id))
	if len(reqs) != 2 || reqs[0].Channel != "email" || !strings.Contains(reqs[0].Variables["Title"], code) {
		t.Fatalf("dispatches for the alert: %+v", reqs)
	}
	var inApp int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notifications WHERE event_type = 'budget.threshold' AND title LIKE '%' || $1`, code).Scan(&inApp); err != nil {
		t.Fatal(err)
	}
	if inApp != 1 {
		t.Fatalf("in-app rows for the alert = %d, want 1", inApp)
	}
	// A second pass sends nothing more for it.
	if _, err := svc.DispatchBudgetAlertEmails(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.forEvent(eventIDFor(got[0].id))); n != 2 {
		t.Fatalf("re-dispatched a sent alert: %d requests", n)
	}

	// A dispatch failure keeps the row pending with a back-off.
	dept2 := uniqueDept()
	t.Setenv(notifications.BudgetAlertDeptEnvKey(dept2), "down@x.test")
	id2, _ := insertDecimalEnvelope(t, pool, dept2, "100")
	if err := reserve(t, pool, p, id2, "90"); err != nil {
		t.Fatal(err)
	}
	failing := &fakeDispatcher{failFor: map[string]bool{"down@x.test": true}}
	if _, err := notifications.NewService(notifications.NewStore(pool), failing).DispatchBudgetAlertEmails(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	f := alertEmailsFor(t, pool, id2, "budget.threshold")
	if len(f) != 1 || f[0].status != "pending" || f[0].attempts != 1 || f[0].due || !strings.Contains(f[0].lastError, "simulated outage") {
		t.Fatalf("after a failed dispatch: %+v", f)
	}

	// Nobody configured for the department and no global list: skipped.
	t.Setenv("BUDGET_ALERT_EMAILS", "")
	id3, _ := insertDecimalEnvelope(t, pool, uniqueDept(), "100")
	if err := reserve(t, pool, p, id3, "95"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DispatchBudgetAlertEmails(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	s := alertEmailsFor(t, pool, id3, "budget.threshold")
	if len(s) != 1 || s[0].status != "skipped" || !strings.Contains(s[0].lastError, "BUDGET_ALERT_EMAILS") {
		t.Fatalf("no recipients: %+v", s)
	}
}

// Finance cutting a plan line below live commitments raises the
// over-commitment alert through the same email path.
func TestOvercommitAlertQueuesEmail(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	t.Setenv("BUDGET_ALERT_THRESHOLDS", "")
	dept := uniqueDept()
	entity := uuid.NewString()
	line := FinancePlanLine{
		Code: "FIN:" + entity + ":" + monthOffset(0) + ":5000:" + dept, Period: monthOffset(0),
		Amount: decimal.RequireFromString("1000"), Dept: dept, Account: "5000", EntityID: entity, Version: 1,
	}
	b, err := p.UpsertBudgetFromFinance(ctx, line)
	if err != nil {
		t.Fatal(err)
	}
	if err := reserve(t, pool, p, b.ID, "800"); err != nil {
		t.Fatal(err)
	}
	line.Amount, line.Version = decimal.RequireFromString("500"), 2
	if _, err := p.UpsertBudgetFromFinance(ctx, line); err != nil {
		t.Fatal(err)
	}
	rows := alertEmailsFor(t, pool, b.ID, "procurement.budget.overcommitted")
	if len(rows) != 1 || rows[0].status != "pending" || rows[0].notificationID == 0 {
		t.Fatalf("over-commit email rows: %+v", rows)
	}
	var body string
	if err := pool.QueryRow(ctx, `SELECT body FROM budget_alert_emails WHERE id = $1`, rows[0].id).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "short by 300.00") {
		t.Fatalf("over-commit body: %q", body)
	}
}
