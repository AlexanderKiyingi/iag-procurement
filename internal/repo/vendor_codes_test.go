package repo

import (
	"context"
	"regexp"
	"testing"
)

var vendorCode = regexp.MustCompile(`^V-\d{4,}$`)

// Every vendor has a readable code from creation, and every read returns it,
// so nothing has to show or link a vendor by its UUID.
func TestVendorsCarryAReadableCode(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()

	a, err := p.CreateVendor(ctx, "Kampala Hardware", "KH", "Spares", "", "", "", "Uganda", "Net 30", 4, "Active", "tester")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	b, err := p.CreateVendor(ctx, "Kampala Hardware", "KH", "Spares", "", "", "", "Uganda", "Net 30", 4, "Active", "tester")
	if err != nil {
		t.Fatalf("create twin: %v", err)
	}
	if !vendorCode.MatchString(a.Code) || !vendorCode.MatchString(b.Code) {
		t.Fatalf("codes %q, %q: want V-0001 style", a.Code, b.Code)
	}
	if a.Code == b.Code {
		t.Fatalf("two vendors share %s", a.Code)
	}

	list, err := p.ListVendors(ctx, 500, 0, "Kampala Hardware")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := 0
	for _, v := range list {
		if (v.ID == a.ID && v.Code == a.Code) || (v.ID == b.ID && v.Code == b.Code) {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("list returned %d of the 2 vendors with their codes: %+v", found, list)
	}
}
