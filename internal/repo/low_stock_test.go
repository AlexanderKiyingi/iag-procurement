package repo

import "testing"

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
