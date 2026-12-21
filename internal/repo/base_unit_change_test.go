package repo

import (
	"math"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/google/uuid"
)

func nearf(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestParseBaseUnitChange(t *testing.T) {
	ch, err := ParseBaseUnitChange(map[string]any{"id": uuid.NewString(), "code": "C", "uom": "bag", "change_id": "c1",
		"old_uom": "kg", "new_uom": "bag", "old_per_new": 60.0})
	if err != nil || !nearf(ch.QtyFactor, 1.0/60) {
		t.Fatalf("%+v %v", ch, err)
	}
	if _, err := ParseBaseUnitChange(map[string]any{"id": uuid.NewString(), "code": "C", "old_uom": "kg"}); err == nil {
		t.Fatal("incomplete change accepted")
	}
}

func TestApplyBaseUnitChangeDB(t *testing.T) {
	p, ctx := testProcurement(t)
	pool := p.pool
	tag := uuid.NewString()[:8]
	fid := uuid.New()
	var itemID string
	if err := pool.QueryRow(ctx, `INSERT INTO items (sku, name, uom, stock, reorder, last_price, finance_item_id, units)
		VALUES ($1, 'Beans', 'kg', 600, 120, 10, $2, '[{"code":"bag","factor":60}]') RETURNING id::text`, "BU-"+tag, fid).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	var vendorID, reqOpen, reqDone, poOpen, poDone string
	if err := pool.QueryRow(ctx, `INSERT INTO vendors (name) VALUES ('V '||$1) RETURNING id::text`, tag).Scan(&vendorID); err != nil {
		t.Fatal(err)
	}
	mk := func(q string, args ...any) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	reqOpen = mk(`INSERT INTO requisitions (title, requester, status) VALUES ('open', 'x', 'Approved') RETURNING id::text`)
	reqDone = mk(`INSERT INTO requisitions (title, requester, status) VALUES ('done', 'x', 'Ordered') RETURNING id::text`)
	poOpen = mk(`INSERT INTO purchase_orders (vendor_id, title, status) VALUES ($1, 'open', 'Issued') RETURNING id::text`, vendorID)
	poDone = mk(`INSERT INTO purchase_orders (vendor_id, title, status) VALUES ($1, 'done', 'Closed') RETURNING id::text`, vendorID)
	for _, r := range []string{reqOpen, reqDone} {
		// 600 kg at 10 per kg, typed as 10 bag at 600 per bag.
		if _, err := pool.Exec(ctx, `INSERT INTO requisition_lines (requisition_id, line_no, item_id, description, qty, uom, est_unit_price,
			entered_qty, entered_uom, uom_factor, entered_est_unit_price) VALUES ($1::uuid, 1, $2::uuid, 'beans', 600, 'kg', 10, 10, 'bag', 60, 600)`, r, itemID); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range []string{poOpen, poDone} {
		// 600 kg at 10, 120 kg received; entered nothing (legacy line).
		if _, err := pool.Exec(ctx, `INSERT INTO po_lines (po_id, item_id, qty, unit_price, received_qty, uom) VALUES ($1::uuid, $2::uuid, 600, 10, 120, 'kg')`, o, itemID); err != nil {
			t.Fatal(err)
		}
	}

	ch := BaseUnitChange{
		Item:     FinanceItem{ID: fid, Code: "BU-" + tag, Name: "Beans", UOM: "bag", Status: "active", HasUnits: true, Units: []uom.ItemUnit{{Code: "kg", Factor: 1.0 / 60}}},
		ChangeID: uuid.NewString(), OldUOM: "kg", NewUOM: "bag", OldPerNew: 60, QtyFactor: 1.0 / 60, Reason: "by the bag",
	}
	out, err := p.ApplyBaseUnitChange(ctx, ch)
	if err != nil || out != BaseUnitApplied {
		t.Fatalf("apply: %s %v", out, err)
	}
	var uomCode string
	var stock, reorder, last float64
	pool.QueryRow(ctx, `SELECT uom, stock::float8, reorder::float8, last_price::float8 FROM items WHERE id::text = $1`, itemID).Scan(&uomCode, &stock, &reorder, &last)
	if uomCode != "bag" || !nearf(stock, 10) || !nearf(reorder, 2) || !nearf(last, 600) {
		t.Fatalf("item: %s %v %v %v", uomCode, stock, reorder, last)
	}
	var units string
	pool.QueryRow(ctx, `SELECT units::text FROM items WHERE id::text = $1`, itemID).Scan(&units)
	if units == "" || units == "[]" {
		t.Fatalf("units not replaced: %s", units)
	}
	type line struct {
		qty, price, eqty, factor, rec float64
		eu, u                         string
	}
	rline := func(id string) (l line) {
		pool.QueryRow(ctx, `SELECT qty::float8, est_unit_price::float8, entered_qty::float8, uom_factor::float8, entered_uom, uom FROM requisition_lines WHERE requisition_id::text = $1`, id).
			Scan(&l.qty, &l.price, &l.eqty, &l.factor, &l.eu, &l.u)
		return
	}
	pline := func(id string) (l line) {
		pool.QueryRow(ctx, `SELECT qty::float8, unit_price::float8, COALESCE(entered_qty, 0)::float8, uom_factor::float8, entered_uom, uom, received_qty::float8 FROM po_lines WHERE po_id::text = $1`, id).
			Scan(&l.qty, &l.price, &l.eqty, &l.factor, &l.eu, &l.u, &l.rec)
		return
	}
	// Open requisition line: 10 bag at 600, typed 10 bag at factor 60 → factor 1.
	if l := rline(reqOpen); !nearf(l.qty, 10) || !nearf(l.price, 600) || !nearf(l.eqty, 10) || !nearf(l.factor, 1) || l.eu != "bag" || l.u != "bag" {
		t.Fatalf("open requisition line: %+v", l)
	}
	if l := rline(reqDone); !nearf(l.qty, 600) || !nearf(l.factor, 60) || l.u != "kg" {
		t.Fatalf("ordered requisition line was rewritten: %+v", l)
	}
	// Open PO line (legacy, no entered figures): rescaled, and what was typed is kept as entered.
	if l := pline(poOpen); !nearf(l.qty, 10) || !nearf(l.price, 600) || !nearf(l.rec, 2) || !nearf(l.eqty, 600) || l.eu != "kg" || !nearf(l.factor, 1.0/60) {
		t.Fatalf("open po line: %+v", l)
	}
	if l := pline(poDone); !nearf(l.qty, 600) || !nearf(l.price, 10) || l.u != "kg" {
		t.Fatalf("closed po line was rewritten: %+v", l)
	}
	var logged int
	pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE action = 'finance.stock_item.base_unit_changed' AND target = $1`, "BU-"+tag).Scan(&logged)
	if logged != 1 {
		t.Fatalf("audit entries: %d", logged)
	}

	// Replay: a no-op.
	if out, err = p.ApplyBaseUnitChange(ctx, ch); err != nil || out != BaseUnitReplayed {
		t.Fatalf("replay: %s %v", out, err)
	}
	pool.QueryRow(ctx, `SELECT stock::float8 FROM items WHERE id::text = $1`, itemID).Scan(&stock)
	if !nearf(stock, 10) {
		t.Fatalf("replay rescaled again: %v", stock)
	}

	// A plain update still saying kg does not relabel the item.
	if _, err := p.ApplyFinanceItem(ctx, FinanceItem{ID: fid, Code: "BU-" + tag, Name: "Beans", UOM: "kg", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	pool.QueryRow(ctx, `SELECT uom FROM items WHERE id::text = $1`, itemID).Scan(&uomCode)
	if uomCode != "bag" {
		t.Fatalf("plain update relabelled the item: %s", uomCode)
	}

	// Unknown item: ignored.
	other := ch
	other.ChangeID = uuid.NewString()
	other.Item.ID, other.Item.Code = uuid.New(), "NOPE-"+tag
	if out, err = p.ApplyBaseUnitChange(ctx, other); err != nil || out != BaseUnitIgnored {
		t.Fatalf("unknown item: %s %v", out, err)
	}
}
