package repo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestChargedDeptRule(t *testing.T) {
	ev := func(m map[string]any) LowStock { return ParseLowStock(m) }
	cases := []struct {
		name string
		l    LowStock
		want string
	}{
		{"shared stock: setting beats the warehouse's guess", ev(map[string]any{"stock_department": "", "department": "Fleet"}), "STORES"},
		{"shared stock, setting unset handled below", ev(map[string]any{"stock_department": ""}), "STORES"},
		{"department stock ignores the setting", ev(map[string]any{"stock_department": "Farm", "department": "Farm"}), "Farm"},
		{"department stock with no department uses env", ev(map[string]any{"stock_department": "Farm"}), "ENV"},
		{"site department ignores the setting", ev(map[string]any{"stock_department": "", "facility_code": "S1", "facility_department": "Construction"}), "Construction"},
		{"site department beats event department", ev(map[string]any{"stock_department": "Farm", "department": "Farm", "facility_department": "Construction"}), "Construction"},
		{"old warehouse, blank department: setting", ev(map[string]any{"department": ""}), "STORES"},
		{"old warehouse, named department: kept", ev(map[string]any{"department": "Fleet"}), "Fleet"},
	}
	for _, c := range cases {
		if got := c.l.ChargedDept("STORES", "ENV"); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	// Setting empty: event department, then env.
	if got := ev(map[string]any{"stock_department": "", "department": "Fleet"}).ChargedDept("", "ENV"); got != "Fleet" {
		t.Errorf("empty setting, guess: %q", got)
	}
	if got := ev(map[string]any{"stock_department": ""}).ChargedDept("", "ENV"); got != "ENV" {
		t.Errorf("empty setting, no guess: %q", got)
	}
	if got := ev(map[string]any{}).ChargedDept(" ", "ENV"); got != "ENV" {
		t.Errorf("old warehouse, nothing set: %q", got)
	}
}

// resetSharedDept blanks the setting when the test ends: it is global, and the
// other low-stock tests share the database.
func resetSharedDept(t *testing.T, p *Procurement) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = p.PutAppSetting(context.Background(), LowStockSharedDeptSetting, json.RawMessage(`""`), "", "t")
	})
}

func TestLowStockSharedDeptSetting(t *testing.T) {
	p, ctx := testProcurement(t)
	resetSharedDept(t, p)
	if _, err := p.PutAppSetting(ctx, LowStockSharedDeptSetting, json.RawMessage(`"STORES"`), "", "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	raise := func(m map[string]any, env string) (string, bool) {
		sku := "LSS-" + strings.ToUpper(uuid.NewString()[:6])
		m["sku"], m["name"], m["uom"], m["qty"], m["min_qty"] = sku, "Nails", "kg", 2.0, 10.0
		r, created, err := p.RaiseLowStockRequisition(ctx, ParseLowStock(m), env, "evt", now)
		if err != nil {
			t.Fatal(err)
		}
		if !created {
			return "", false
		}
		return r.Dept, true
	}
	if d, ok := raise(map[string]any{"stock_department": "", "department": "Fleet"}, "ENV"); !ok || d != "STORES" {
		t.Fatalf("shared stock: %q %v", d, ok)
	}
	if d, _ := raise(map[string]any{"stock_department": "Farm", "department": "Farm"}, "ENV"); d != "Farm" {
		t.Fatalf("department stock: %q", d)
	}
	if d, _ := raise(map[string]any{"stock_department": "", "facility_code": "S1", "facility_department": "Construction"}, "ENV"); d != "Construction" {
		t.Fatalf("site: %q", d)
	}

	// Blank the setting: the change is seen at once in this process (cache cleared).
	if _, err := p.PutAppSetting(ctx, LowStockSharedDeptSetting, json.RawMessage(`""`), "", "t"); err != nil {
		t.Fatal(err)
	}
	if d, _ := raise(map[string]any{"stock_department": "", "department": "Fleet"}, "ENV"); d != "Fleet" {
		t.Fatalf("empty setting, guess: %q", d)
	}
	if d, _ := raise(map[string]any{"stock_department": ""}, "ENV"); d != "ENV" {
		t.Fatalf("empty setting, no guess: %q", d)
	}
}

// An open shared-stock restock raised with no department gets the setting's
// department on the next event for the same shortage.
func TestLowStockRefreshFillsBlankFromSetting(t *testing.T) {
	p, ctx := testProcurement(t)
	resetSharedDept(t, p)
	if _, err := p.PutAppSetting(ctx, LowStockSharedDeptSetting, json.RawMessage(`""`), "", "t"); err != nil {
		t.Fatal(err)
	}
	sku := "LSF-" + strings.ToUpper(uuid.NewString()[:6])
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	ev := ParseLowStock(map[string]any{"sku": sku, "name": "Discs", "uom": "pcs", "qty": 1.0, "min_qty": 10.0, "stock_department": ""})
	r, created, err := p.RaiseLowStockRequisition(ctx, ev, "", "e1", now)
	if err != nil || !created || r.Dept != "" {
		t.Fatalf("first: %+v %v %v", r, created, err)
	}
	if _, err := p.PutAppSetting(ctx, LowStockSharedDeptSetting, json.RawMessage(`"STORES"`), "", "t"); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev, "", "e2", now.Add(time.Hour)); err != nil || created {
		t.Fatalf("second: %v %v", created, err)
	}
	var dept string
	if err := p.pool.QueryRow(ctx, `SELECT COALESCE(dept,'') FROM requisitions WHERE id::text = $1`, r.ID).Scan(&dept); err != nil {
		t.Fatal(err)
	}
	if dept != "STORES" {
		t.Fatalf("dept after refresh = %q", dept)
	}
}
