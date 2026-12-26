package repo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func countRefs(t *testing.T, p *Procurement, like string) int {
	t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT count(*) FROM requisitions WHERE origin_system = $1 AND origin_ref LIKE $2`, OriginWarehouse, like).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLowStockSiteRefPrefixes(t *testing.T) {
	if got, want := lowStockSiteRefPrefix("A1", "", ""), "lowstock-pool:A1:*general:"; got != want {
		t.Fatalf("central: %q want %q", got, want)
	}
	if got, want := lowStockSiteRefPrefix("A1", "Fleet", " Site:One "), "lowstock-pool:A1:fleet:site%3Aone:"; got != want {
		t.Fatalf("site: %q want %q", got, want)
	}
	l := ParseLowStock(map[string]any{"sku": "A", "facility_code": " S1 ", "facility_name": "Site 1", "facility_department": "Farm"})
	if l.FacilityCode != "S1" || l.FacilityName != "Site 1" || l.FacilityDepartment != "Farm" {
		t.Fatalf("parse: %+v", l)
	}
}

// A central-pool event (no facility fields) still finds the request raised
// under today's key; sites never collide with it or each other.
func TestLowStockBySite(t *testing.T) {
	p, ctx := testProcurement(t)
	sku := "LSS-" + strings.ToUpper(uuid.NewString()[:6])
	if _, err := p.CreateItem(ctx, sku, "Cement", "Hardware", "bag", 0, 0, 0, "UGX", "", nil, "t"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	ev := func(m map[string]any) LowStock {
		base := map[string]any{"sku": sku, "name": "Cement", "uom": "bag", "qty": 1.0, "min_qty": 10.0, "stock_department": ""}
		for k, v := range m {
			base[k] = v
		}
		return ParseLowStock(base)
	}
	deptA, deptB := uniqueDept(), uniqueDept()

	// Central request raised under today's key.
	central, created, err := p.RaiseLowStockRequisition(ctx, ev(nil), "", "e1", now)
	if err != nil || !created {
		t.Fatalf("central: %v %v", created, err)
	}
	if central.OriginRef != "lowstock-pool:"+sku+":*general:2026-12" {
		t.Fatalf("central key changed: %q", central.OriginRef)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev(nil), "", "e2", now.Add(time.Hour)); err != nil || created {
		t.Fatalf("central repeat: %v %v", created, err)
	}

	// Two sites: each raises its own, charged to the site's department.
	siteA := map[string]any{"facility_code": "KLA-01", "facility_name": "Kampala Yard", "facility_department": deptA}
	siteB := map[string]any{"facility_code": "MBR-01", "facility_name": "Mbarara Yard", "facility_department": deptB}
	ra, created, err := p.RaiseLowStockRequisition(ctx, ev(siteA), "", "e3", now)
	if err != nil || !created {
		t.Fatalf("site A: %v %v", created, err)
	}
	rb, created, err := p.RaiseLowStockRequisition(ctx, ev(siteB), "", "e4", now)
	if err != nil || !created {
		t.Fatalf("site B: %v %v", created, err)
	}
	if ra.Dept != deptA || rb.Dept != deptB {
		t.Fatalf("depts: %q %q", ra.Dept, rb.Dept)
	}
	if ra.OriginRef != "lowstock-pool:"+sku+":*general:kla-01:2026-12" {
		t.Fatalf("site key: %q", ra.OriginRef)
	}
	var why string
	_ = p.pool.QueryRow(ctx, `SELECT COALESCE(justification,'') FROM requisitions WHERE id::text=$1`, ra.ID).Scan(&why)
	if !strings.Contains(why, "at Kampala Yard") {
		t.Fatalf("justification: %q", why)
	}
	// Same site again: no second request. Event department wins when named.
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev(siteA), "", "e5", now.Add(time.Hour)); err != nil || created {
		t.Fatalf("site A repeat: %v %v", created, err)
	}
	if n := countRefs(t, p, "lowstock-pool:"+sku+":%"); n != 3 {
		t.Fatalf("requests=%d want 3", n)
	}

	// Closing the central request does not let a site's open request hide a
	// new central one, and a month-like site code cannot be mistaken for it.
	if _, err := p.pool.Exec(ctx, `UPDATE requisitions SET status = 'rejected' WHERE id::text = $1`, central.ID); err != nil {
		t.Fatal(err)
	}
	next := time.Date(2027, 1, 5, 8, 0, 0, 0, time.UTC)
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev(nil), "", "e6", next); err != nil || !created {
		t.Fatalf("central next month with open site requests: %v %v", created, err)
	}
	tricky := map[string]any{"facility_code": "2027-01", "facility_department": deptA}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev(tricky), "", "e7", next); err != nil || !created {
		t.Fatalf("month-like site code: %v %v", created, err)
	}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev(tricky), "", "e8", next.Add(time.Hour)); err != nil || created {
		t.Fatalf("month-like site code repeat: %v %v", created, err)
	}

	// Event department overrides the site's; refresh fills only that site.
	blank := map[string]any{"facility_code": "GUL-01"}
	rg, created, err := p.RaiseLowStockRequisition(ctx, ev(blank), "", "e9", now)
	if err != nil || !created || rg.Dept != "" {
		t.Fatalf("blank site: %v %v dept=%q", created, err, rg.Dept)
	}
	named := map[string]any{"facility_code": "GUL-01", "department": deptB}
	if _, created, err := p.RaiseLowStockRequisition(ctx, ev(named), "", "e10", now.Add(time.Hour)); err != nil || created {
		t.Fatalf("named later: %v %v", created, err)
	}
	var got string
	_ = p.pool.QueryRow(ctx, `SELECT COALESCE(dept,'') FROM requisitions WHERE id::text=$1`, rg.ID).Scan(&got)
	if got != deptB {
		t.Fatalf("refresh did not fill site request: %q", got)
	}
	_ = p.pool.QueryRow(ctx, `SELECT COALESCE(dept,'') FROM requisitions WHERE id::text=$1`, ra.ID).Scan(&got)
	if got != deptA {
		t.Fatalf("refresh leaked into another site: %q", got)
	}
}
