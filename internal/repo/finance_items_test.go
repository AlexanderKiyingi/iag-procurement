package repo

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
)

func TestParseFinanceItem(t *testing.T) {
	id := uuid.New()
	fi, err := ParseFinanceItem(map[string]any{
		"id": id.String(), "code": " FLT-OIL ", "name": "Engine oil", "uom": "l",
		"category_code": "FLEET-SPARE", "status": "Active", "material_class": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if fi.ID != id || fi.Code != "FLT-OIL" || fi.Name != "Engine oil" || fi.UOM != "l" || fi.Category != "FLEET-SPARE" || fi.Status != "active" {
		t.Errorf("parsed %+v", fi)
	}
	for name, data := range map[string]map[string]any{
		"no id":   {"code": "X"},
		"bad id":  {"id": "nope", "code": "X"},
		"no code": {"id": id.String()},
	} {
		if _, err := ParseFinanceItem(data); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: err = %v, want ErrInvalidArgument", name, err)
		}
	}
	if fi, _ := ParseFinanceItem(map[string]any{"id": id.String(), "code": "X"}); fi.Name != "X" {
		t.Errorf("name defaults to code, got %q", fi.Name)
	}
	if !IsFinanceItemEvent("finance.stock_item.status_changed") || IsFinanceItemEvent("finance.stock_item.requested") {
		t.Error("IsFinanceItemEvent")
	}
}

func TestApplyFinanceItem(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the finance item link test")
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

	type row struct {
		sku, name, uom, category, status, link string
		lastPrice                              float64
	}
	read := func(id string) row {
		t.Helper()
		var r row
		if err := pool.QueryRow(ctx, `
			SELECT sku, name, uom, category, finance_status, COALESCE(finance_item_id::text, ''), last_price::float8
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
	apply := func(fi FinanceItem, want string) {
		t.Helper()
		got, err := p.ApplyFinanceItem(ctx, fi)
		if err != nil {
			t.Fatalf("apply %s: %v", fi.Code, err)
		}
		if got != want {
			t.Fatalf("apply %s = %q, want %q", fi.Code, got, want)
		}
	}

	// One unlinked item with the SKU (case and spaces differ): linked, its
	// identity follows finance, purchasing fields stay.
	existing := insert(" oil-" + tag + " ")
	oil := FinanceItem{ID: uuid.New(), Code: "OIL-" + tag, Name: "Engine oil", UOM: "l", Status: "active"}
	apply(oil, FinanceItemLinked)
	r := read(existing)
	if r.link != oil.ID.String() || r.sku != "OIL-"+tag || r.name != "Engine oil" || r.uom != "l" || r.status != "active" {
		t.Errorf("after link: %+v", r)
	}
	if r.category != "Purchasing cat" || r.lastPrice != 125 {
		t.Errorf("purchasing fields overwritten: %+v", r)
	}

	// Renamed and retired in finance: follows by id; a blank uom keeps ours.
	oil.Name, oil.UOM, oil.Status = "Engine oil 15W-40", "", "retired"
	apply(oil, FinanceItemUpdated)
	if r := read(existing); r.name != "Engine oil 15W-40" || r.uom != "l" || r.status != "retired" {
		t.Errorf("after rename: %+v", r)
	}

	// Unknown to procurement and active: created, linked, in base currency.
	filter := FinanceItem{ID: uuid.New(), Code: "FILTER-" + tag, Name: "Oil filter", Category: "FLEET-SPARE", Status: "active"}
	apply(filter, FinanceItemNew)
	var createdID, currency string
	if err := pool.QueryRow(ctx, `SELECT id::text, currency FROM items WHERE finance_item_id = $1`, filter.ID).Scan(&createdID, &currency); err != nil {
		t.Fatalf("created item: %v", err)
	}
	if r := read(createdID); r.sku != "FILTER-"+tag || r.category != "FLEET-SPARE" || r.uom != "ea" || currency != BaseCurrency() {
		t.Errorf("created: %+v currency %s", r, currency)
	}
	apply(filter, FinanceItemUpdated) // a resend is harmless

	// Unknown and still a draft (or retired): nothing to buy, not created.
	draft := FinanceItem{ID: uuid.New(), Code: "DRAFT-" + tag, Name: "New part", Status: "draft"}
	apply(draft, FinanceItemWaiting)
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE finance_item_id = $1`, draft.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("draft created: %d %v", n, err)
	}
	draft.Status = "active"
	apply(draft, FinanceItemNew)

	// Two unlinked items share a SKU: neither is linked, both are listed.
	dupA, dupB := insert("DUP-"+tag), insert("dup-"+tag)
	apply(FinanceItem{ID: uuid.New(), Code: "DUP-" + tag, Name: "Belt", Status: "active"}, FinanceItemAmbiguous)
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
