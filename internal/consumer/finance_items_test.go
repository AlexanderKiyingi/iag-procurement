package consumer

import (
	"context"
	"testing"
)

// With PROCUREMENT_FOLLOW_ITEMS off, finance's item events are ignored: the
// repo (nil here) is never reached. On, a malformed one is dropped, not
// retried forever.
func TestFinanceStockItemEventsGated(t *testing.T) {
	off := NewFinance(FinanceConfig{}, nil)
	for _, typ := range []string{"finance.stock_item.created", "finance.stock_item.updated", "finance.stock_item.status_changed"} {
		if err := off.handle(context.Background(), []byte(`{"type":"`+typ+`","id":"e1","data":{"id":"x","code":"A"}}`)); err != nil {
			t.Fatalf("%s with follow off: %v", typ, err)
		}
	}
	on := NewFinance(FinanceConfig{FollowItems: true}, nil)
	if err := on.handle(context.Background(), []byte(`{"type":"finance.stock_item.created","id":"e2","data":{"code":"A"}}`)); err != nil {
		t.Fatalf("malformed event must be dropped: %v", err)
	}
}
