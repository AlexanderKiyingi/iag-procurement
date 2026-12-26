package consumer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-procurement/backend/internal/repo"
)

// History back-fill: fleet.fuel.request_snapshot, against a real database.
// Requires TEST_DATABASE_URL; skipped otherwise.

func snapshotEvent(t *testing.T, data map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": uuid.NewString(), "type": fuelRequestSnapshot, "source": "iag-fleet",
		"time": time.Now().UTC().Format(time.RFC3339), "data": data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// fleetEnvelopeFor makes a FLEET envelope for one month. Each test uses its own
// months so envelopes from other tests stay out of the picture.
func fleetEnvelopeFor(t *testing.T, ctx context.Context, p *repo.Procurement, period string, allocated float64) string {
	t.Helper()
	b, err := p.CreateBudget(ctx, "FLT-"+period+"-"+uuid.NewString()[:6], period, allocated, repo.BackfillDept, "tester")
	if err != nil {
		t.Fatalf("budget %s: %v", period, err)
	}
	return b.ID
}

type backfilledRow struct {
	id, status, budgetID, dept, docNo, created, note string
	backfilled                                       bool
	committed                                        bool
}

func readBackfilled(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ref string) backfilledRow {
	t.Helper()
	var r backfilledRow
	if err := pool.QueryRow(ctx, `
		SELECT id::text, status, COALESCE(budget_id::text, ''), dept, COALESCE(doc_no, ''),
		       to_char(created_at, 'YYYY-MM-DD'), backfill_note, backfilled_at IS NOT NULL, budget_committed
		FROM requisitions WHERE origin_system = 'fleet' AND origin_ref = $1`, ref,
	).Scan(&r.id, &r.status, &r.budgetID, &r.dept, &r.docNo, &r.created, &r.note, &r.backfilled, &r.committed); err != nil {
		t.Fatalf("read requisition %s: %v", ref, err)
	}
	return r
}

func fulfilledSnapshot(ref, raised, fillDate, total string) map[string]any {
	return map[string]any{
		"requestId": ref, "requestNo": "FR-X", "status": "fulfilled", "vehicleId": "VH-1",
		"requester": "Ops", "dept": "Distribution", "litres": "40.00", "estTotal": "200000.00",
		"currency": "UGX", "raisedAt": raised, "approvedAt": raised, "approvedBy": "fleet-mgr",
		"fill": map[string]any{
			"recordId": "FUEL-" + ref, "fillNo": "FL-X", "documentRef": "fleet:FUEL-" + ref,
			"date": fillDate, "total": total, "litres": "39.50",
		},
	}
}

func TestFleetFuelBackfillBooksSpendInTheFillsMonth(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	march := fleetEnvelopeFor(t, ctx, p, "2019-03", 1_000_000)
	april := fleetEnvelopeFor(t, ctx, p, "2019-04", 1_000_000)
	ref := "FREQ-" + uuid.NewString()

	ev := snapshotEvent(t, fulfilledSnapshot(ref, "2019-03-02T08:00:00Z", "2019-03-04T00:00:00Z", "198500.00"))
	if err := c.handle(ctx, ev); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	r := readBackfilled(t, ctx, pool, ref)
	if r.status != repo.FleetFuelStatusFulfilled || r.budgetID != march || r.dept != repo.BackfillDept || !r.backfilled || r.note != "" {
		t.Fatalf("requisition: %+v, want Fulfilled on the March envelope", r)
	}
	if r.created != "2019-03-02" || !strings.Contains(r.docNo, "-2019-") {
		t.Errorf("dated %s, doc %s: want raised date and a 2019 number", r.created, r.docNo)
	}
	if b := readFuelBudget(t, ctx, pool, march); b.spent != 198500 || b.pre != 0 || b.remaining != 801500 {
		t.Fatalf("March envelope: %+v", b)
	}
	if b := readFuelBudget(t, ctx, pool, april); b.spent != 0 {
		t.Fatalf("April envelope charged: %+v", b)
	}

	// Republishing the history must not book the fill twice.
	if err := c.handle(ctx, ev); err != nil {
		t.Fatalf("second snapshot: %v", err)
	}
	if b := readFuelBudget(t, ctx, pool, march); b.spent != 198500 {
		t.Fatalf("spend booked twice: %+v", b)
	}
}

func TestFleetFuelBackfillWithNoEnvelopeIsReported(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	ref := "FREQ-" + uuid.NewString()
	// A closed envelope for the month does not count either.
	closed := fleetEnvelopeFor(t, ctx, p, "2018-07", 1_000_000)
	if _, err := pool.Exec(ctx, `UPDATE budgets SET period_closed_at = NOW() WHERE id = $1`, closed); err != nil {
		t.Fatal(err)
	}
	if err := c.handle(ctx, snapshotEvent(t, fulfilledSnapshot(ref, "2018-07-10T08:00:00Z", "2018-07-11T00:00:00Z", "50000.00"))); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	r := readBackfilled(t, ctx, pool, ref)
	if r.status != repo.FleetFuelStatusFulfilled || r.budgetID != "" || !strings.Contains(r.note, "2018-07") {
		t.Fatalf("requisition: %+v, want Fulfilled, no budget, a note naming the month", r)
	}
	if b := readFuelBudget(t, ctx, pool, closed); b.spent != 0 {
		t.Fatalf("closed envelope charged: %+v", b)
	}
	report, err := p.FleetFuelBackfill(ctx)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	found := false
	for _, n := range report.Notes {
		if n.DocNo == r.docNo {
			found = true
		}
	}
	if !found || report.Total == 0 || report.ByStatus[repo.FleetFuelStatusFulfilled] == 0 {
		t.Fatalf("report misses it: %+v", report)
	}
}

func TestFleetFuelBackfillApprovedHoldsThenLiveFillSettles(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	fleetEnvelopeFor(t, ctx, p, time.Now().UTC().Format("2006-01"), 5_000_000)
	ref := "FREQ-" + uuid.NewString()

	if err := c.handle(ctx, snapshotEvent(t, map[string]any{
		"requestId": ref, "status": "approved", "dept": "", "litres": "60.00", "estTotal": "300000.00",
		"currency": "UGX", "raisedAt": "2026-11-20T08:00:00Z", "approvedAt": "2026-11-21T08:00:00Z",
	})); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	r := readBackfilled(t, ctx, pool, ref)
	if r.status != "Approved for Procurement" || r.budgetID == "" || !r.committed || r.note != "" {
		t.Fatalf("requisition: %+v, want approved with a hold", r)
	}
	before := readFuelBudget(t, ctx, pool, r.budgetID)
	if before.pre < 300000 {
		t.Fatalf("no hold on %s: %+v", r.budgetID, before)
	}

	// The fill happens after the switch-on and arrives live.
	if err := c.handle(ctx, fleetEvent(t, fuelRecorded, map[string]string{
		"amount": "290000.00", "currency": "UGX", "documentRef": "fleet:FUEL-L", "fuelRequestId": ref,
	})); err != nil {
		t.Fatalf("recorded: %v", err)
	}
	after := readFuelBudget(t, ctx, pool, r.budgetID)
	if after.pre != before.pre-300000 || after.spent != before.spent+290000 {
		t.Fatalf("settle: before %+v after %+v", before, after)
	}
	if got := readBackfilled(t, ctx, pool, ref); got.status != repo.FleetFuelStatusFulfilled {
		t.Fatalf("status %q", got.status)
	}
}

func TestFleetFuelBackfillApprovedOverBudgetWaits(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "hard") // written for a hard stop
	ctx, pool, p, c := fleetFuelHarness(t)
	fleetEnvelopeFor(t, ctx, p, time.Now().UTC().Format("2006-01"), 1_000)
	ref := "FREQ-" + uuid.NewString()
	if err := c.handle(ctx, snapshotEvent(t, map[string]any{
		"requestId": ref, "status": "approved", "estTotal": "900000000000.00", "currency": "UGX",
		"raisedAt": "2026-11-20T08:00:00Z",
	})); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	r := readBackfilled(t, ctx, pool, ref)
	if r.status != "Pending Approval" || r.committed || r.note == "" {
		t.Fatalf("requisition: %+v, want pending, no hold, a note", r)
	}
}

func TestFleetFuelBackfillClosedRequestsCarryNoMoney(t *testing.T) {
	ctx, pool, _, c := fleetFuelHarness(t)
	for status, want := range map[string]string{"cancelled": repo.FleetFuelStatusCancelled, "rejected": "Rejected"} {
		ref := "FREQ-" + uuid.NewString()
		if err := c.handle(ctx, snapshotEvent(t, map[string]any{
			"requestId": ref, "status": status, "estTotal": "100000.00", "currency": "UGX",
			"raisedAt": "2019-05-01T08:00:00Z",
		})); err != nil {
			t.Fatalf("%s snapshot: %v", status, err)
		}
		r := readBackfilled(t, ctx, pool, ref)
		if r.status != want || r.budgetID != "" || r.committed {
			t.Errorf("%s: %+v", status, r)
		}
	}

	// A request still waiting in fleet is not history.
	ref := "FREQ-" + uuid.NewString()
	if err := c.handle(ctx, snapshotEvent(t, map[string]any{"requestId": ref, "status": "submitted"})); err != nil {
		t.Fatalf("submitted snapshot: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM requisitions WHERE origin_ref = $1`, ref).Scan(&n); err != nil || n != 0 {
		t.Fatalf("submitted request imported: n=%d err=%v", n, err)
	}
}

func TestFleetFuelBackfillSettlesALiveImport(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	dept, budgetID := fuelDeptBudget(t, ctx, p, 1_000_000)
	ref := "FREQ-" + uuid.NewString()
	if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
		"requestId": ref, "status": "approved", "estTotal": "100000.00", "currency": "UGX", "dept": dept,
	})); err != nil {
		t.Fatalf("approved: %v", err)
	}
	snap := fulfilledSnapshot(ref, "2026-12-01T08:00:00Z", "2026-12-02T00:00:00Z", "95000.00")
	if err := c.handle(ctx, snapshotEvent(t, snap)); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	r := readBackfilled(t, ctx, pool, ref)
	if r.status != repo.FleetFuelStatusFulfilled || r.backfilled || r.budgetID != budgetID {
		t.Fatalf("requisition: %+v, want the live one fulfilled in place", r)
	}
	if b := readFuelBudget(t, ctx, pool, budgetID); b.spent != 95000 {
		t.Fatalf("spend: %+v", b)
	}
}

func TestFleetFuelSinceSkipsOldLiveEvents(t *testing.T) {
	ctx, pool, p, _ := fleetFuelHarness(t)
	c := NewFleet(FleetConfig{Since: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)}, p)
	old, fresh := "FREQ-"+uuid.NewString(), "FREQ-"+uuid.NewString()
	for ref, at := range map[string]string{old: "2026-12-01T10:00:00Z", fresh: "2026-12-21T10:00:00Z"} {
		raw, _ := json.Marshal(map[string]any{
			"id": uuid.NewString(), "type": fuelRequestApproved, "source": "iag-fleet", "time": at,
			"data": map[string]string{"requestId": ref, "status": "approved", "estTotal": "1000.00", "currency": "UGX"},
		})
		if err := c.handle(ctx, raw); err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM requisitions WHERE origin_ref = $1`, old).Scan(&n)
	if n != 0 {
		t.Fatalf("event before the cut-off was imported")
	}
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM requisitions WHERE origin_ref = $1`, fresh).Scan(&n)
	if n != 1 {
		t.Fatalf("event after the cut-off was not imported")
	}
}
