package consumer

import (
	"context"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/uom"
)

// With PROCUREMENT_FOLLOW_ITEMS off, finance's item events are ignored: the
// repo (nil here) is never reached. On, a malformed one is dropped, not
// retried forever.
func TestFinanceStockItemEventsGated(t *testing.T) {
	off := NewFinance(FinanceConfig{}, nil)
	for _, typ := range []string{"finance.stock_item.created", "finance.stock_item.updated", "finance.stock_item.status_changed", "finance.stock_item.base_unit_changed"} {
		if err := off.handle(context.Background(), []byte(`{"type":"`+typ+`","id":"e1","data":{"id":"x","code":"A"}}`)); err != nil {
			t.Fatalf("%s with follow off: %v", typ, err)
		}
	}
	on := NewFinance(FinanceConfig{FollowItems: true}, nil)
	if err := on.handle(context.Background(), []byte(`{"type":"finance.stock_item.created","id":"e2","data":{"code":"A"}}`)); err != nil {
		t.Fatalf("malformed event must be dropped: %v", err)
	}
}

// An incomplete base_unit_changed is dropped (never retried, never applied as
// a plain update) when following.
func TestBaseUnitChangedIncompleteDropped(t *testing.T) {
	on := NewFinance(FinanceConfig{FollowItems: true}, nil)
	if err := on.handle(context.Background(), []byte(`{"type":"finance.stock_item.base_unit_changed","id":"e3","data":{"id":"00000000-0000-0000-0000-000000000001","code":"A","uom":"bag"}}`)); err != nil {
		t.Fatalf("incomplete change must be dropped: %v", err)
	}
}

// Finance owns units: finance.unit.* applies to the live catalogue with no
// flag and no repo; a malformed one is dropped.
func TestFinanceUnitEventsApplyUnit(t *testing.T) {
	t.Cleanup(func() { uom.Apply(nil, nil) })
	uom.Apply(nil, nil)
	c := NewFinance(FinanceConfig{}, nil)
	ev := `{"type":"finance.unit.created","id":"u1","data":{"code":"xlb","name":"Test pound","symbol":"xlb","family":"mass","to_ref":0.45359237,"decimals":3,"active":true}}`
	if err := c.handle(context.Background(), []byte(ev)); err != nil {
		t.Fatal(err)
	}
	u, ok := uom.Default().Lookup("xlb")
	if !ok || u.Family != uom.Mass || u.ToRef != 0.45359237 {
		t.Fatalf("unit not applied: %+v ok=%v", u, ok)
	}
	if err := c.handle(context.Background(), []byte(`{"type":"finance.unit.updated","id":"u2","data":{"code":"zz"}}`)); err != nil {
		t.Fatalf("malformed unit event must be dropped: %v", err)
	}
	if _, ok := uom.Default().Lookup("zz"); ok {
		t.Fatal("malformed unit event applied")
	}
}
