package consumer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestFuelRequisitionTitle(t *testing.T) {
	cases := []struct {
		d    fuelRequestApprovedData
		want string
	}{
		{fuelRequestApprovedData{RequestID: "9f1c", RequestNo: "FR-2026-000012", VehiclePlate: "UBA 001A", Litres: "120.00"}, "Fuel — 120.00L (UBA 001A, FR-2026-000012)"},
		{fuelRequestApprovedData{RequestID: "9f1c", RequestNo: "FR-2026-000012"}, "Fuel (FR-2026-000012)"},
		{fuelRequestApprovedData{RequestID: "9f1c", Litres: "40.00"}, "Fuel — 40.00L"},
	}
	for _, c := range cases {
		if got := fuelRequisitionTitle(c.d); got != c.want {
			t.Errorf("fuelRequisitionTitle(%+v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// Non-approved transitions and unrelated event types must be ignored before the
// repo is ever touched — verified here with a nil repo so any DB call panics.
func TestFleetHandleIgnoresNonSourcingEvents(t *testing.T) {
	c := &Fleet{repo: nil}
	ctx := context.Background()

	rejected, _ := json.Marshal(map[string]any{
		"type": fuelRequestApproved,
		"id":   "evt-1",
		"data": map[string]any{"requestId": "FREQ-1", "status": "rejected"},
	})
	if err := c.handle(ctx, rejected); err != nil {
		t.Fatalf("rejected fuel request: unexpected err %v", err)
	}

	other, _ := json.Marshal(map[string]any{
		"type": "fleet.fuel.recorded",
		"id":   "evt-2",
		"data": map[string]any{"amount": "100"},
	})
	if err := c.handle(ctx, other); err != nil {
		t.Fatalf("unrelated event: unexpected err %v", err)
	}
}

func TestFleetHandleDropsApprovedWithoutRequestID(t *testing.T) {
	c := &Fleet{repo: nil}
	approvedNoRef, _ := json.Marshal(map[string]any{
		"type": fuelRequestApproved,
		"id":   "evt-3",
		"data": map[string]any{"status": "approved"},
	})
	if err := c.handle(context.Background(), approvedNoRef); err != nil {
		t.Fatalf("approved-without-ref: unexpected err %v", err)
	}
}

// A Fleet order becomes one requisition, and is withdrawn when Fleet cancels.
func TestFleetPurchaseOrderImport(t *testing.T) {
	ctx, pool, p, c := fleetFuelHarness(t)
	ref := uuid.NewString()
	order := map[string]string{"orderId": ref, "reference": "PO-7", "supplier": "Parts Ltd", "part": "Brake pads",
		"quantity": "4", "unitCost": "9000.00", "total": "36000.00", "currency": "UGX", "approvedBy": "asha@x.co", "expectedDate": "2027-02-01"}
	for range 2 {
		if err := c.handle(ctx, fleetEvent(t, purchaseOrderApproved, order)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := p.GetRequisitionByOrigin(ctx, "fleet", ref)
	if err != nil {
		t.Fatal(err)
	}
	if r.Title != "Brake pads × 4 (Fleet order PO-7)" || r.Total != 36000 || r.Status != "Pending Approval" || r.NeededBy != "2027-02-01" || r.Dept != "FLEET" {
		t.Errorf("imported %+v", r)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM requisitions WHERE origin_ref = $1`, ref).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d requisitions for one order (%v)", n, err)
	}
	if err := c.handle(ctx, fleetEvent(t, purchaseOrderCancelled, map[string]string{"orderId": ref})); err != nil {
		t.Fatal(err)
	}
	if _, status, _, _ := readFleetRequisition(t, ctx, pool, ref); status != "Cancelled" {
		t.Errorf("after Fleet cancelled: %s", status)
	}
	// One with nothing to buy is dropped, not retried for ever.
	if err := c.handle(ctx, fleetEvent(t, purchaseOrderApproved, map[string]string{"orderId": uuid.NewString()})); err != nil {
		t.Errorf("an empty order: %v", err)
	}
}
