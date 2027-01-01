package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/google/uuid"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/models"
)

func TestParseItemUnits(t *testing.T) {
	data := map[string]any{"units": []any{
		map[string]any{"code": "bag", "factor": 60.0, "purposes": []any{"purchase", "issue"}, "defaults": []any{"purchase"}},
	}}
	u, present, err := ParseItemUnits(data)
	if err != nil || !present || len(u) != 1 || u[0].Code != "bag" || u[0].Factor != 60 {
		t.Fatalf("units = %+v %v %v", u, present, err)
	}
	if got := ItemPurchaseUnit("kg", u); got != "bag" {
		t.Errorf("purchase unit = %q", got)
	}
	if got := ItemPurchaseUnit("KGS", nil); got != "kg" {
		t.Errorf("no units: purchase unit = %q", got)
	}
	// No key: leave stored units alone. Empty array: finance removed them all.
	if _, present, _ := ParseItemUnits(map[string]any{"code": "X"}); present {
		t.Error("absent key reported as present")
	}
	if u, present, _ := ParseItemUnits(map[string]any{"units": []any{}}); !present || len(u) != 0 {
		t.Error("empty array must be present and empty")
	}
	if _, _, err := ParseItemUnits(map[string]any{"units": "bag"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("bad shape: %v", err)
	}
}

func TestCanonicalUnit(t *testing.T) {
	for in, want := range map[string]string{"KGS": "kg", " litre ": "L", "bags": "bag", "weird": "weird", "": ""} {
		if got := canonicalUnit(in); got != want {
			t.Errorf("canonicalUnit(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIdentityUnits(t *testing.T) {
	u := identityUnits(5, "", "KGS", 10)
	if u.BaseQty != 5 || u.Factor != 1 || u.EnteredUOM != "kg" || u.BaseUOM != "kg" || u.BasePrice != 10 {
		t.Errorf("blank unit: %+v", u)
	}
}

func TestGrnEventCarriesBaseQuantity(t *testing.T) {
	_, body, err := events.BuildGrnPosted(events.GrnPosted{
		GrnID: "g", Quantity: "600",
		Lines: []events.GrnPostedLine{{SKU: "MAIZE", Qty: 600, UOM: "KGS"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Data map[string]any }
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	if env.Data["base_quantity"] != "600" || env.Data["quantity"] != "600" || env.Data["uom"] != "kg" {
		t.Errorf("grn data = %v", env.Data)
	}
	// Mixed units have no single unit.
	_, body, _ = events.BuildGrnPosted(events.GrnPosted{GrnID: "g", Quantity: "3",
		Lines: []events.GrnPostedLine{{SKU: "A", Qty: 1, UOM: "kg"}, {SKU: "B", Qty: 2, UOM: "L"}}})
	env.Data = nil
	_ = json.Unmarshal(body, &env)
	if _, ok := env.Data["uom"]; ok || env.Data["base_quantity"] != "3" {
		t.Errorf("mixed data = %v", env.Data)
	}
	_, body, _ = events.BuildReturnPosted(events.ReturnPosted{ReturnID: "r", Quantity: "60",
		Lines: []events.ReturnPostedLine{{SKU: "A", Qty: 60, UOM: "kg"}}})
	_ = json.Unmarshal(body, &env)
	if env.Data["base_quantity"] != "60" || env.Data["uom"] != "kg" {
		t.Errorf("return data = %v", env.Data)
	}
	_, body, _ = events.BuildInvoiceReceived(events.InvoiceReceived{DocumentRef: "d", Quantity: "600"})
	_ = json.Unmarshal(body, &env)
	if env.Data["base_quantity"] != "600" {
		t.Errorf("invoice data = %v", env.Data)
	}
}

// followedItem makes an item linked to finance, with finance's units applied
// the way the consumer does.
func followedItem(t *testing.T, p *Procurement, ctx context.Context, base string, units []map[string]any) models.Item {
	t.Helper()
	tag := strings.ToUpper(uuid.NewString()[:8])
	data := map[string]any{"id": uuid.NewString(), "code": "UOM-" + tag, "name": "Maize " + tag, "uom": base, "status": "active"}
	if units != nil {
		data["units"] = units
	}
	fi, err := ParseFinanceItem(data)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := p.ApplyFinanceItem(ctx, fi); err != nil || out != FinanceItemNew {
		t.Fatalf("apply = %q %v", out, err)
	}
	var id string
	if err := p.pool.QueryRow(ctx, `SELECT id::text FROM items WHERE finance_item_id = $1`, fi.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return models.Item{ID: id, SKU: fi.Code}
}

var bag60 = []map[string]any{{"code": "bag", "factor": 60.0, "purposes": []string{"purchase", "issue"}, "defaults": []string{"purchase"}}}

func TestItemEventStoresAndKeepsUnits(t *testing.T) {
	p, ctx := testProcurement(t)
	it := followedItem(t, p, ctx, "kg", bag60)
	list, err := p.ListItems(ctx, 50, 0, it.SKU)
	if err != nil || len(list) != 1 || len(list[0].Units) != 1 || list[0].PurchaseUnit != "bag" {
		t.Fatalf("list = %+v %v", list, err)
	}
	// An event with no units key leaves them alone.
	fi, _ := ParseFinanceItem(map[string]any{"id": uuid.NewString(), "code": it.SKU, "name": "Renamed", "uom": "kg", "status": "active"})
	var fid uuid.UUID
	_ = p.pool.QueryRow(ctx, `SELECT finance_item_id FROM items WHERE id::text = $1`, it.ID).Scan(&fid)
	fi.ID = fid
	if _, err := p.ApplyFinanceItem(ctx, fi); err != nil {
		t.Fatal(err)
	}
	list, _ = p.ListItems(ctx, 50, 0, it.SKU)
	if len(list[0].Units) != 1 || list[0].Name != "Renamed" {
		t.Fatalf("units lost on an event without units: %+v", list[0])
	}
	// An empty list removes them.
	fi.Units, fi.HasUnits = nil, true
	if _, err := p.ApplyFinanceItem(ctx, fi); err != nil {
		t.Fatal(err)
	}
	list, _ = p.ListItems(ctx, 50, 0, it.SKU)
	if len(list[0].Units) != 0 {
		t.Fatalf("units not cleared: %+v", list[0].Units)
	}
}

func TestResolveItemLine(t *testing.T) {
	p, ctx := testProcurement(t)
	defer SetUOMStrict(false)
	it := followedItem(t, p, ctx, "kg", bag60)

	u, err := ResolveItemLine(ctx, p.pool, it.ID, 10, "bag", 420000, "purchase")
	if err != nil || u.BaseQty != 600 || u.Factor != 60 || u.BasePrice != 7000 || u.EnteredUOM != "bag" || u.BaseUOM != "kg" {
		t.Fatalf("bag: %+v %v", u, err)
	}
	// Blank = base; same-family catalogue unit converts; label canonicalised.
	if u, _ := ResolveItemLine(ctx, p.pool, it.ID, 5, "", 10, "purchase"); u.BaseQty != 5 || u.Factor != 1 {
		t.Errorf("blank: %+v", u)
	}
	if u, _ := ResolveItemLine(ctx, p.pool, it.ID, 2, "t", 1000000, "purchase"); u.BaseQty != 2000 || u.BasePrice != 1000 {
		t.Errorf("tonne: %+v", u)
	}
	if u, _ := ResolveItemLine(ctx, p.pool, it.ID, 3, "KGS", 1, "purchase"); u.EnteredUOM != "kg" || u.BaseQty != 3 {
		t.Errorf("KGS: %+v", u)
	}
	// A unit that does not convert: accepted at factor 1 (warn only) ...
	if u, err := ResolveItemLine(ctx, p.pool, it.ID, 4, "L", 1, "purchase"); err != nil || u.BaseQty != 4 || u.Factor != 1 {
		t.Errorf("lenient: %+v %v", u, err)
	}
	// Only the decimal places are wrong: keep the real factor (0.5 bag = 30 kg).
	if u, err := ResolveItemLine(ctx, p.pool, it.ID, 0.5, "bag", 420000, "purchase"); err != nil || u.BaseQty != 30 || u.Factor != 60 {
		t.Errorf("half a bag, lenient: %+v %v", u, err)
	}
	// ... and refused when strict, without showing a database id.
	SetUOMStrict(true)
	if _, err := ResolveItemLine(ctx, p.pool, it.ID, 0.5, "bag", 420000, "purchase"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("half a bag, strict: %v", err)
	}
	_, err = ResolveItemLine(ctx, p.pool, it.ID, 4, "L", 1, "purchase")
	if !errors.Is(err, ErrInvalidArgument) || strings.Contains(err.Error(), it.ID) || !strings.Contains(err.Error(), "Maize") {
		t.Errorf("strict: %v", err)
	}
	// A purpose the unit is not allowed for.
	limited := followedItem(t, p, ctx, "kg", []map[string]any{{"code": "bag", "factor": 50.0, "purposes": []string{"issue"}}})
	if _, err := ResolveItemLine(ctx, p.pool, limited.ID, 1, "bag", 1, "purchase"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("purpose: %v", err)
	}
	SetUOMStrict(false)

	// Not following (no finance link): free text as before, label canonicalised.
	plain, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Plain", "Supplies", "KGS", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil || plain.UOM != "kg" {
		t.Fatalf("plain item = %+v %v", plain, err)
	}
	SetUOMStrict(true)
	if u, err := ResolveItemLine(ctx, p.pool, plain.ID, 7, "bag", 3, "purchase"); err != nil || u.BaseQty != 7 || u.Factor != 1 || u.BasePrice != 3 {
		t.Errorf("unfollowed: %+v %v", u, err)
	}
	SetUOMStrict(false)
}

func TestPOAndReceiptConvertUnits(t *testing.T) {
	p, ctx := outboxProcurement(t)
	p.SetApprovalThreshold(1_000_000_000)
	it := followedItem(t, p, ctx, "kg", bag60)
	v, err := p.CreateVendor(ctx, "V "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "NET30", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 100_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	// 10 bag at 420,000 a bag = UGX 4,200,000, whatever the unit.
	po, err := p.CreatePurchaseOrder(ctx, v.ID, "UOM", "UGX", b.ID, "", nil,
		[]models.PoLine{{ItemID: it.ID, Qty: 10, UOM: "bag", Price: 420000}}, "buyer-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if po.Total != 4_200_000 {
		t.Errorf("total = %v", po.Total)
	}
	got, err := p.GetPurchaseOrder(ctx, po.ID)
	if err != nil {
		t.Fatal(err)
	}
	l := got.Items[0]
	if l.Qty != 600 || l.Price != 7000 || l.EnteredQty == nil || *l.EnteredQty != 10 || l.EnteredUOM != "bag" || l.UOMFactor != 60 || *l.EnteredPrice != 420000 {
		t.Fatalf("po line = %+v", l)
	}
	// Receive 4 bags and 100 kg: 340 kg, priced from the order.
	f := p3Fixture{vendorID: v.ID, poID: po.ID, items: []string{it.ID}, budgetID: b.ID, dept: dept}
	g, err := receive(p, ctx, f, "Posted",
		models.GrnLine{ItemID: it.ID, Qty: 4, UOM: "bag", PoLineID: &l.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Lines) != 1 || g.Lines[0].Qty != 240 || g.Lines[0].UnitPrice != 7000 || g.Lines[0].EnteredUOM != "bag" || *g.Lines[0].EnteredQty != 4 {
		t.Fatalf("grn line = %+v", g.Lines)
	}
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: it.ID, Qty: 100, UOM: "kg", PoLineID: &l.ID}); err != nil {
		t.Fatal(err)
	}
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 340 {
		t.Fatalf("received = %v, want 340 kg", s.qty)
	}
	// 7 more bags is 420 kg: over the 360 still open.
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: it.ID, Qty: 7, UOM: "bag", PoLineID: &l.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("over-receipt in bags: %v", err)
	}
	// What finance is told: the posted receipt's quantity in kg.
	ev := outboxPayloads(t, p, ctx, "procurement.grn.posted", g.ID)
	if len(ev) != 1 || ev[0]["base_quantity"] != "240" || ev[0]["uom"] != "kg" {
		t.Errorf("grn.posted = %v", ev)
	}
	// Editing the order sends the base figures back unchanged: still 600 kg.
	po2, err := p.CreatePurchaseOrder(ctx, v.ID, "UOM2", "UGX", b.ID, "", nil,
		[]models.PoLine{{ItemID: it.ID, Qty: 10, UOM: "bag", Price: 420000}}, "buyer-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	po = po2
	lines := []models.PoLine{{ItemID: it.ID, Qty: 600, Price: 7000}}
	if _, err := p.UpdatePurchaseOrder(ctx, po.ID, nil, nil, nil, nil, nil, nil, &lines, nil, "t"); err != nil {
		t.Fatal(err)
	}
	got, _ = p.GetPurchaseOrder(ctx, po.ID)
	if got.Items[0].Qty != 600 || got.Items[0].UOMFactor != 1 {
		t.Errorf("after edit = %+v", got.Items[0])
	}
}

func TestRequisitionLinesConvertUnits(t *testing.T) {
	p, ctx := testProcurement(t)
	it := followedItem(t, p, ctx, "kg", bag60)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var reqID string
	if err := tx.QueryRow(ctx, `INSERT INTO requisitions (title, dept, requester, priority, status, total, currency) VALUES ('t','D','r','Low','Draft',0,'UGX') RETURNING id::text`).Scan(&reqID); err != nil {
		t.Skipf("cannot seed a requisition here: %v", err)
	}
	in := []RequisitionLineInput{
		{ItemID: it.ID, Qty: 2, UOM: "bag", EstUnitPrice: 420000},
		{Description: "Hire", Qty: 1, UOM: "LOT"},
	}
	if err := replaceRequisitionLines(ctx, tx, reqID, in); err != nil {
		t.Fatal(err)
	}
	rs := []*models.Requisition{{ID: reqID}}
	if err := attachRequisitionLines(ctx, tx, rs); err != nil {
		t.Fatal(err)
	}
	l := rs[0].Lines[0]
	if l.Qty != 120 || l.UOM != "kg" || l.EstUnitPrice != 7000 || *l.EnteredQty != 2 || l.EnteredUOM != "bag" || l.UOMFactor != 60 || l.EstTotal != 840000 {
		t.Fatalf("line = %+v", l)
	}
	if same, err := sameRequisitionLines(ctx, tx, reqID, in); err != nil || !same {
		t.Errorf("lines as typed are unchanged: %v %v", same, err)
	}
	asRead := []RequisitionLineInput{{ItemID: it.ID, Qty: 120, UOM: "kg", EstUnitPrice: 7000}, in[1]}
	if same, err := sameRequisitionLines(ctx, tx, reqID, asRead); err != nil || !same {
		t.Errorf("lines as read are unchanged: %v %v", same, err)
	}
}

// A unit Finance adds after start-up converts on a followed kg item, with no
// redeploy: the line conversion reads uom.Default() at use.
func TestResolveItemLineAppliedUnit(t *testing.T) {
	p, ctx := testProcurement(t)
	defer SetUOMStrict(false)
	t.Cleanup(func() { uom.Apply(nil, nil) })
	uom.Apply(nil, nil)
	it := followedItem(t, p, ctx, "kg", bag60)

	SetUOMStrict(true)
	if _, err := ResolveItemLine(ctx, p.pool, it.ID, 10, "xlb", 100, "purchase"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("xlb before it is applied: %v", err)
	}
	uom.Apply([]uom.Unit{{Code: "xlb", Name: "Test pound", Symbol: "xlb", Family: uom.Mass, ToRef: 0.45359237, Decimals: 3, Active: true}}, nil)
	u, err := ResolveItemLine(ctx, p.pool, it.ID, 10, "xlb", 100, "purchase")
	if err != nil || u.BaseUOM != "kg" || u.EnteredUOM != "xlb" || u.BaseQty < 4.535 || u.BaseQty > 4.536 {
		t.Fatalf("10 xlb: %+v %v", u, err)
	}
}

// Finance uses the supplier's terms only when nobody gave a due date.
func TestInvoiceEventSaysWhetherTheDueDateWasGiven(t *testing.T) {
	day := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
	for _, given := range []bool{true, false} {
		_, body, err := events.BuildInvoiceReceived(events.InvoiceReceived{DocumentRef: "d", DueDate: &day, DueDateGiven: given, InvoiceDate: &day})
		if err != nil {
			t.Fatal(err)
		}
		var evt struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(body, &evt); err != nil {
			t.Fatal(err)
		}
		if evt.Data["dueDateGiven"] != given || evt.Data["invoiceDate"] != "2026-09-12" || evt.Data["dueDate"] != "2026-09-12" {
			t.Fatalf("given %v: %v", given, evt.Data)
		}
	}
}
