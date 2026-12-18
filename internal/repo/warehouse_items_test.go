package repo

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
)

func TestParseWarehouseItem(t *testing.T) {
	id := uuid.New()
	wi, err := ParseWarehouseItem(map[string]any{
		"item_id": id.String(), "sku": " FLT-OIL ", "name": "Engine oil", "uom": "l",
		"category_name": "Fleet spare parts", "status": "active", "updated_at": "2026-12-18T09:30:00.000Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if wi.ItemID != id || wi.SKU != "FLT-OIL" || wi.Name != "Engine oil" || wi.UOM != "l" ||
		wi.CategoryName != "Fleet spare parts" || wi.Status != "active" ||
		!wi.UpdatedAt.Equal(time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("parsed %+v", wi)
	}
	for name, data := range map[string]map[string]any{
		"no id":  {"sku": "X"},
		"bad id": {"item_id": "nope", "sku": "X"},
		"no sku": {"item_id": id.String()},
	} {
		if _, err := ParseWarehouseItem(data); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: err = %v, want ErrInvalidArgument", name, err)
		}
	}
	if wi, _ := ParseWarehouseItem(map[string]any{"item_id": id.String(), "sku": "X"}); wi.Name != "X" {
		t.Errorf("name defaults to sku, got %q", wi.Name)
	}
}

func TestApplyWarehouseItem(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the warehouse item link test")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	p := NewProcurement(pool)
	tag := strings.ToUpper(uuid.NewString()[:8])
	t0 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	type row struct {
		sku, name, uom, category, status, link string
		lastPrice                              float64
	}
	read := func(id string) row {
		t.Helper()
		var r row
		if err := pool.QueryRow(ctx, `
			SELECT sku, name, uom, category, warehouse_status, COALESCE(warehouse_item_id::text, ''), last_price::float8
			FROM items WHERE id::text = $1`, id,
		).Scan(&r.sku, &r.name, &r.uom, &r.category, &r.status, &r.link, &r.lastPrice); err != nil {
			t.Fatalf("read item %s: %v", id, err)
		}
		return r
	}
	insert := func(sku string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO items (sku, name, category, uom, last_price) VALUES ($1, 'old name', 'Purchasing cat', 'ea', 125)
			RETURNING id::text`, sku).Scan(&id); err != nil {
			t.Fatalf("insert item: %v", err)
		}
		return id
	}
	apply := func(wi WarehouseItem, want string) {
		t.Helper()
		got, err := p.ApplyWarehouseItem(ctx, wi)
		if err != nil {
			t.Fatalf("apply %s: %v", wi.SKU, err)
		}
		if got != want {
			t.Fatalf("apply %s = %q, want %q", wi.SKU, got, want)
		}
	}

	// One unlinked item with the SKU (case and spaces differ): linked, its
	// identity follows warehouse, purchasing fields stay.
	existing := insert(" oil-" + tag + " ")
	whOil := WarehouseItem{ItemID: uuid.New(), SKU: "OIL-" + tag, Name: "Engine oil", UOM: "l", Status: "active", UpdatedAt: t0}
	apply(whOil, WarehouseItemLinked)
	r := read(existing)
	if r.link != whOil.ItemID.String() || r.sku != "OIL-"+tag || r.name != "Engine oil" || r.uom != "l" || r.status != "active" {
		t.Errorf("after link: %+v", r)
	}
	if r.category != "Purchasing cat" || r.lastPrice != 125 {
		t.Errorf("purchasing fields overwritten: %+v", r)
	}

	// Renamed in warehouse: follows by id, not by SKU.
	whOil.SKU, whOil.Name, whOil.Status, whOil.UpdatedAt = "OIL2-"+tag, "Engine oil 15W-40", "obsolete", t0.Add(time.Hour)
	apply(whOil, WarehouseItemUpdated)
	if r := read(existing); r.sku != "OIL2-"+tag || r.name != "Engine oil 15W-40" || r.status != "obsolete" {
		t.Errorf("after rename: %+v", r)
	}

	// An older event arriving late changes nothing.
	older := whOil
	older.SKU, older.UpdatedAt = "OIL-OLD-"+tag, t0
	apply(older, WarehouseItemStale)
	if r := read(existing); r.sku != "OIL2-"+tag {
		t.Errorf("stale event applied: %+v", r)
	}

	// Unknown to procurement: created, linked, in base currency.
	whFilter := WarehouseItem{ItemID: uuid.New(), SKU: "FILTER-" + tag, Name: "Oil filter", UOM: "ea", CategoryName: "Fleet spare parts", Status: "active"}
	apply(whFilter, WarehouseItemCreated)
	var createdID, currency string
	if err := pool.QueryRow(ctx, `SELECT id::text, currency FROM items WHERE warehouse_item_id = $1`, whFilter.ItemID).Scan(&createdID, &currency); err != nil {
		t.Fatalf("created item: %v", err)
	}
	if r := read(createdID); r.sku != "FILTER-"+tag || r.category != "Fleet spare parts" || currency != BaseCurrency() {
		t.Errorf("created: %+v currency %s", r, currency)
	}
	apply(whFilter, WarehouseItemUpdated) // a resend is harmless

	// Two unlinked items share a SKU: neither is linked, both are listed.
	dupA, dupB := insert("DUP-"+tag), insert("dup-"+tag)
	apply(WarehouseItem{ItemID: uuid.New(), SKU: "DUP-" + tag, Name: "Belt", Status: "active"}, WarehouseItemAmbiguous)
	if read(dupA).link != "" || read(dupB).link != "" {
		t.Error("an ambiguous SKU was linked")
	}
	unlinked, err := p.ListUnlinkedStockItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, u := range unlinked {
		if u.ID == dupA || u.ID == dupB {
			seen[u.ID] = u.Duplicate
		}
		if u.ID == existing || u.ID == createdID {
			t.Errorf("linked item %s listed as unlinked", u.ID)
		}
	}
	if !seen[dupA] || !seen[dupB] {
		t.Errorf("duplicates not listed as such: %v", seen)
	}
}
