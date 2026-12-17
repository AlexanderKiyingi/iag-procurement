package repo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// An item can be deleted only if it was never ordered or received, and never
// if it is in the fuel catalogue fleet buys from.
func TestDeleteItemOnlyWhenUnused(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	sfx := strings.ToUpper(uuid.NewString()[:6])

	unused, err := p.CreateItem(ctx, "DEL-NEW-"+sfx, "Mistake", "spares", "pcs", 0, 0, 0, "UGX", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteItem(ctx, unused.ID, "test"); err != nil {
		t.Fatalf("unused item: %v", err)
	}

	used, err := p.CreateItem(ctx, "DEL-USED-"+sfx, "Bearing", "spares", "pcs", 0, 0, 0, "UGX", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	var vendorID, poID string
	if err := pool.QueryRow(ctx, `INSERT INTO vendors (id, name) VALUES (gen_random_uuid(), 'V') RETURNING id::text`).Scan(&vendorID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO purchase_orders (id, vendor_id, title) VALUES (gen_random_uuid(), $1, 'PO') RETURNING id::text`, vendorID).Scan(&poID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO po_lines (po_id, item_id, qty, unit_price) VALUES ($1, $2, 1, 1)`, poID, used.ID); err != nil {
		t.Fatal(err)
	}
	err = p.DeleteItem(ctx, used.ID, "test")
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "1 purchase order line(s)") {
		t.Fatalf("ordered item: err = %v, want a conflict naming the PO line", err)
	}

	fuel, err := p.CreateItem(ctx, "FUEL-TEST-"+sfx, "Test fuel", "fuel", "litre", 0, 0, 0, "UGX", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteItem(ctx, fuel.ID, "test"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "fuel catalogue") {
		t.Fatalf("fuel item: err = %v, want the fuel catalogue refusal", err)
	}

	if err := p.DeleteItem(ctx, uuid.NewString(), "test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing item: %v", err)
	}
}
