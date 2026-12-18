package repo

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestLowStockRestockQty(t *testing.T) {
	cases := []struct {
		in   LowStock
		want float64
	}{
		{LowStock{Qty: 5, MinQty: 10, MaxQty: 50, ReorderQty: 20}, 20},
		{LowStock{Qty: 5, MinQty: 10, MaxQty: 50}, 45},
		{LowStock{Qty: 5, MinQty: 10}, 5},
		{LowStock{Qty: 10, MinQty: 10}, 0},
	}
	for _, c := range cases {
		if got := c.in.RestockQty(); got != c.want {
			t.Errorf("%+v: got %v want %v", c.in, got, c.want)
		}
	}
	l := ParseLowStock(map[string]any{"sku": " A1 ", "qty": "2.5", "min_qty": 10.0, "department": "Roastery"})
	if l.SKU != "A1" || l.Qty != 2.5 || l.MinQty != 10 || l.Department != "Roastery" {
		t.Fatalf("parse = %+v", l)
	}
}

func TestParseLowStockStockDepartmentAndNullMax(t *testing.T) {
	parse := func(raw string) LowStock {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		return ParseLowStock(m)
	}
	// Older warehouse: no stock_department key.
	if l := parse(`{"sku":"A1","qty":2,"min_qty":10,"max_qty":0,"department":"Fleet"}`); l.HasStockDepartment || l.StockDepartment != "" {
		t.Fatalf("absent: %+v", l)
	}
	// "" and null both mean the General pool, and are present.
	for _, raw := range []string{`{"sku":"A1","stock_department":""}`, `{"sku":"A1","stock_department":null}`} {
		if l := parse(raw); !l.HasStockDepartment || l.StockDepartment != "" {
			t.Fatalf("%s: %+v", raw, l)
		}
	}
	if l := parse(`{"sku":"A1","stock_department":" Fleet "}`); !l.HasStockDepartment || l.StockDepartment != "Fleet" {
		t.Fatalf("named pool: %+v", l)
	}
	// max_qty null or omitted: restock back up to the minimum.
	for _, raw := range []string{
		`{"sku":"A1","qty":2,"min_qty":10,"max_qty":null}`,
		`{"sku":"A1","qty":2,"min_qty":10}`,
		`{"sku":"A1","qty":"2","min_qty":"10","max_qty":null,"reorder_qty":null}`,
	} {
		l := parse(raw)
		if l.MaxQty != 0 || l.RestockQty() != 8 {
			t.Fatalf("%s: %+v restock=%v", raw, l, l.RestockQty())
		}
	}
}

func TestLowStockPoolRefs(t *testing.T) {
	cases := []struct{ sku, pool, want string }{
		{"A1", "", "lowstock-pool:A1:*general:"},
		{"A1", "  ", "lowstock-pool:A1:*general:"},
		{"A1", "Fleet", "lowstock-pool:A1:fleet:"},
		{"A1", " FLEET ", "lowstock-pool:A1:fleet:"},
		// A department literally called General is not the General pool.
		{"A1", "General", "lowstock-pool:A1:general:"},
		// ":" (and "*", "%") are escaped, so the parts cannot shift.
		{"A:1", "b", "lowstock-pool:A%3A1:b:"},
		{"A", "1:b", "lowstock-pool:A:1%3Ab:"},
		{"A1", "*general", "lowstock-pool:A1:%2Ageneral:"},
		{"A%3A1", "x", "lowstock-pool:A%253A1:x:"},
	}
	seen := map[string]string{}
	for _, c := range cases {
		got := lowStockPoolRefPrefix(c.sku, c.pool)
		if got != c.want {
			t.Errorf("(%q,%q) = %q want %q", c.sku, c.pool, got, c.want)
		}
		if !strings.HasPrefix(got, lowStockPoolSKUPrefix(c.sku)) {
			t.Errorf("(%q,%q): %q lacks the SKU prefix", c.sku, c.pool, got)
		}
		// Pool refs never look like the charged-department ones.
		if strings.HasPrefix(got, "lowstock:") {
			t.Errorf("(%q,%q): %q collides with the old prefix", c.sku, c.pool, got)
		}
		key := c.sku + "\x00" + strings.ToLower(strings.TrimSpace(c.pool))
		if other, ok := seen[got]; ok && other != key {
			t.Errorf("%q built from two different shortages", got)
		}
		seen[got] = key
	}
	// Old-style refs are unchanged.
	if got := lowStockRefPrefix("A1", lowStockDeptKey(" Fleet ")); got != "lowstock:A1:fleet:" {
		t.Errorf("charged-dept prefix = %q", got)
	}
	if got := lowStockLegacyRefPrefix("A1"); got != "lowstock:A1:" {
		t.Errorf("legacy prefix = %q", got)
	}
}

func TestLowStockMonthIsKampala(t *testing.T) {
	// 22:30 UTC on 31 Dec is already 1 Jan in Kampala (UTC+3).
	if got := lowStockMonth(time.Date(2026, 12, 31, 22, 30, 0, 0, time.UTC)); got != "2027-01" {
		t.Errorf("month = %s", got)
	}
	if got := lowStockMonth(time.Date(2026, 12, 31, 20, 59, 0, 0, time.UTC)); got != "2026-12" {
		t.Errorf("month = %s", got)
	}
}
