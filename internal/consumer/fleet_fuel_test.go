package consumer

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
	"iag-procurement/backend/internal/repo"
)

// These drive the fleet consumer with the event JSON fleet publishes, against a
// real database. Requires TEST_DATABASE_URL; skipped otherwise.

func fleetFuelHarness(t *testing.T) (context.Context, *pgxpool.Pool, *repo.Procurement, *Fleet) {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the fleet fuel consumer test")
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
	p := repo.NewProcurement(pool)
	return ctx, pool, p, NewFleet(FleetConfig{}, p)
}

func fleetEvent(t *testing.T, typ string, data map[string]string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": uuid.NewString(), "type": typ, "source": "iag-fleet", "data": data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type fuelBudget struct {
	pre, committed, spent, remaining float64
}

func readFuelBudget(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) fuelBudget {
	t.Helper()
	var b fuelBudget
	if err := pool.QueryRow(ctx,
		`SELECT pre_committed, committed, spent, remaining FROM budgets WHERE id = $1`, id,
	).Scan(&b.pre, &b.committed, &b.spent, &b.remaining); err != nil {
		t.Fatalf("read budget: %v", err)
	}
	return b
}

func readFleetRequisition(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ref string) (id, status, budgetID, dept string) {
	t.Helper()
	if err := pool.QueryRow(ctx, `
		SELECT id::text, status, COALESCE(budget_id::text, ''), dept
		FROM requisitions WHERE origin_system = 'fleet' AND origin_ref = $1`, ref,
	).Scan(&id, &status, &budgetID, &dept); err != nil {
		t.Fatalf("read requisition %s: %v", ref, err)
	}
	return
}

// approve walks the imported requisition through the tier engine with every
// permission, as the desks would.
func approveFleetRequisition(t *testing.T, ctx context.Context, p *repo.Procurement, id string) {
	t.Helper()
	if _, _, err := p.ApproveRequisitionTier(ctx, id, "approver-"+uuid.NewString(),
		func(string) bool { return true }, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
}

// A unique dept per test keeps envelopes from other tests out of the picture.
func fuelDeptBudget(t *testing.T, ctx context.Context, p *repo.Procurement, allocated float64) (dept, budgetID string) {
	t.Helper()
	dept = "FuelTest-" + uuid.NewString()[:8]
	b, err := p.CreateBudget(ctx, "FT-"+uuid.NewString(), "FYTEST", allocated, dept, "tester")
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	return dept, b.ID
}

func TestFleetFuelApproveThenFulfilMovesReservationToSpent(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	dept, budgetID := fuelDeptBudget(t, ctx, p, 1_000_000)
	ref := "FREQ-" + uuid.NewString()

	if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
		"requestId": ref, "vehicleId": "VH-1", "status": "approved", "approvedBy": "fleet-mgr",
		"litres": "100.00", "estTotal": "500000.00", "currency": "UGX", "dept": dept,
	})); err != nil {
		t.Fatalf("approved event: %v", err)
	}
	id, status, gotBudget, _ := readFleetRequisition(t, ctx, pool, ref)
	if status != "Pending Approval" || gotBudget != budgetID {
		t.Fatalf("import: status=%q budget=%q, want Pending Approval on %s", status, gotBudget, budgetID)
	}

	approveFleetRequisition(t, ctx, p, id)
	if b := readFuelBudget(t, ctx, pool, budgetID); b.pre != 500000 || b.spent != 0 {
		t.Fatalf("after approval: %+v, want pre=500000 spent=0", b)
	}

	// The pump came in under the estimate: 480,000 actually drawn.
	recorded := fleetEvent(t, fuelRecorded, map[string]string{
		"amount": "480000.00", "currency": "UGX", "documentRef": "fleet:FUEL-1",
		"vehicleId": "VH-1", "litres": "96.00", "fuelRequestId": ref, "dept": dept,
	})
	if err := c.handle(ctx, recorded); err != nil {
		t.Fatalf("recorded event: %v", err)
	}
	b := readFuelBudget(t, ctx, pool, budgetID)
	if b.pre != 0 || b.spent != 480000 || b.remaining != 520000 {
		t.Fatalf("after fulfilment: %+v, want pre=0 spent=480000 remaining=520000", b)
	}
	if _, status, _, _ := readFleetRequisition(t, ctx, pool, ref); status != repo.FleetFuelStatusFulfilled {
		t.Fatalf("status = %q, want %q", status, repo.FleetFuelStatusFulfilled)
	}

	// Redelivery must not book the spend twice.
	if err := c.handle(ctx, recorded); err != nil {
		t.Fatalf("redelivered event: %v", err)
	}
	if b := readFuelBudget(t, ctx, pool, budgetID); b.spent != 480000 {
		t.Fatalf("redelivery booked spend again: spent=%.0f", b.spent)
	}
}

func TestFleetFuelCancelReleasesReservation(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	dept, budgetID := fuelDeptBudget(t, ctx, p, 1_000_000)
	ref := "FREQ-" + uuid.NewString()

	if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
		"requestId": ref, "status": "approved", "estTotal": "300000.00", "currency": "UGX", "dept": dept,
	})); err != nil {
		t.Fatalf("approved event: %v", err)
	}
	id, _, _, _ := readFleetRequisition(t, ctx, pool, ref)
	approveFleetRequisition(t, ctx, p, id)
	if b := readFuelBudget(t, ctx, pool, budgetID); b.pre != 300000 {
		t.Fatalf("after approval: pre=%.0f, want 300000", b.pre)
	}

	cancelled := fleetEvent(t, fuelRequestCancelled, map[string]string{
		"requestId": ref, "status": "cancelled", "cancelledBy": "fleet-mgr",
	})
	if err := c.handle(ctx, cancelled); err != nil {
		t.Fatalf("cancelled event: %v", err)
	}
	b := readFuelBudget(t, ctx, pool, budgetID)
	if b.pre != 0 || b.spent != 0 || b.remaining != 1_000_000 {
		t.Fatalf("after cancel: %+v, want everything released", b)
	}
	if _, status, _, _ := readFleetRequisition(t, ctx, pool, ref); status != repo.FleetFuelStatusCancelled {
		t.Fatalf("status = %q, want %q", status, repo.FleetFuelStatusCancelled)
	}

	// A late fuel record for a withdrawn requisition changes nothing, and a
	// second cancel is a no-op.
	for _, raw := range [][]byte{cancelled, fleetEvent(t, fuelRecorded, map[string]string{
		"amount": "300000.00", "currency": "UGX", "documentRef": "fleet:FUEL-2", "fuelRequestId": ref,
	})} {
		if err := c.handle(ctx, raw); err != nil {
			t.Fatalf("replay: %v", err)
		}
	}
	if b := readFuelBudget(t, ctx, pool, budgetID); b.pre != 0 || b.spent != 0 {
		t.Fatalf("after replays: %+v, want untouched", b)
	}
}

func TestFleetFuelCancelBeforeApprovalOnlyWithdraws(t *testing.T) {
	// Cancelled while still on the desks: nothing was reserved, nothing to
	// release, but it must leave the queue.
	ctx, pool, p, c := fleetFuelHarness(t)
	dept, budgetID := fuelDeptBudget(t, ctx, p, 1_000_000)
	ref := "FREQ-" + uuid.NewString()

	if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
		"requestId": ref, "status": "approved", "estTotal": "200000.00", "currency": "UGX", "dept": dept,
	})); err != nil {
		t.Fatalf("approved event: %v", err)
	}
	if err := c.handle(ctx, fleetEvent(t, fuelRequestCancelled, map[string]string{"requestId": ref})); err != nil {
		t.Fatalf("cancelled event: %v", err)
	}
	if _, status, _, _ := readFleetRequisition(t, ctx, pool, ref); status != repo.FleetFuelStatusCancelled {
		t.Fatalf("status = %q, want %q", status, repo.FleetFuelStatusCancelled)
	}
	if b := readFuelBudget(t, ctx, pool, budgetID); b.pre != 0 || b.remaining != 1_000_000 {
		t.Fatalf("budget moved: %+v", b)
	}
}

func TestFleetFuelWithoutBudgetIsImportedNotDropped(t *testing.T) {
	// No envelope for the dept: the request used to vanish, which left fleet's
	// gate with no requisition and let the fuel skip every desk.
	ctx, pool, _, c := fleetFuelHarness(t)
	ref := "FREQ-" + uuid.NewString()
	dept := "NoBudget-" + uuid.NewString()[:8]

	if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
		"requestId": ref, "status": "approved", "estTotal": "100000.00", "currency": "UGX", "dept": dept,
	})); err != nil {
		t.Fatalf("approved event: %v", err)
	}
	_, status, budgetID, gotDept := readFleetRequisition(t, ctx, pool, ref)
	if status != "Pending Approval" || budgetID != "" || gotDept != dept {
		t.Fatalf("got status=%q budget=%q dept=%q, want an unbudgeted Pending Approval requisition for %s",
			status, budgetID, gotDept, dept)
	}
}

func TestFleetFuelBlankDeptChargesMaint(t *testing.T) {
	ctx, pool, _, c := fleetFuelHarness(t)
	ref := "FREQ-" + uuid.NewString()
	if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
		"requestId": ref, "status": "approved", "estTotal": "100000.00", "currency": "UGX",
	})); err != nil {
		t.Fatalf("approved event: %v", err)
	}
	if _, _, _, dept := readFleetRequisition(t, ctx, pool, ref); dept != fleetFuelDefaultDept {
		t.Fatalf("dept = %q, want %q", dept, fleetFuelDefaultDept)
	}
}

func TestFleetFuelRecordWithoutRequestIsIgnored(t *testing.T) {
	// Fuel logged straight to /fuel has no requisition; the consumer must not
	// error (which would stall the partition) or touch anything.
	_, _, _, c := fleetFuelHarness(t)
	if err := c.handle(context.Background(), fleetEvent(t, fuelRecorded, map[string]string{
		"amount": "50000.00", "currency": "UGX", "documentRef": "fleet:FUEL-X",
	})); err != nil {
		t.Fatalf("direct fuel record: %v", err)
	}
}

func TestFleetFuelSpendIsConvertedToBase(t *testing.T) {
	// Envelopes are kept in the base currency. Fuel bought in another currency
	// is converted at the current rate, and left off spent (reservation still
	// released) when there is no rate.
	ctx, pool, p, c := fleetFuelHarness(t)
	cur := "Z" + strings.ToUpper(uuid.NewString()[:2]) // a currency no other test rates
	if err := p.UpsertFXRate(ctx, cur, "", 3700, time.Now()); err != nil {
		t.Fatalf("fx rate: %v", err)
	}

	for _, tc := range []struct {
		name, currency string
		wantSpent      float64
	}{
		{"rated currency", cur, 370000},
		{"unrated currency", "Q" + strings.ToUpper(uuid.NewString()[:2]), 0},
	} {
		dept, budgetID := fuelDeptBudget(t, ctx, p, 1_000_000)
		ref := "FREQ-" + uuid.NewString()
		if err := c.handle(ctx, fleetEvent(t, fuelRequestApproved, map[string]string{
			"requestId": ref, "status": "approved", "estTotal": "400000.00", "currency": "UGX", "dept": dept,
		})); err != nil {
			t.Fatalf("%s: approved event: %v", tc.name, err)
		}
		id, _, _, _ := readFleetRequisition(t, ctx, pool, ref)
		approveFleetRequisition(t, ctx, p, id)

		if err := c.handle(ctx, fleetEvent(t, fuelRecorded, map[string]string{
			"amount": "100.00", "currency": tc.currency, "documentRef": "fleet:FUEL-FX", "fuelRequestId": ref,
		})); err != nil {
			t.Fatalf("%s: recorded event: %v", tc.name, err)
		}
		b := readFuelBudget(t, ctx, pool, budgetID)
		if b.pre != 0 || b.spent != tc.wantSpent {
			t.Errorf("%s: %+v, want pre=0 spent=%.0f", tc.name, b, tc.wantSpent)
		}
	}
}
