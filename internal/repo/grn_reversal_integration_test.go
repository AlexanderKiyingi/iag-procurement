package repo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/outbox"
)

// postService receives qty of the order's service line, has the department
// head accept it and posts it.
func postService(t *testing.T, p *Procurement, ctx context.Context, f p3Fixture, svc models.PoLine, qty float64) *models.Grn {
	t.Helper()
	g, err := receive(p, ctx, f, "Draft", models.GrnLine{PoLineID: &svc.ID, Qty: qty})
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := p.AcceptService(ctx, g.ID, ServiceAcceptance{From: day, To: day, Actor: "head@x",
		OwnDept: func(d string) bool { return d == f.dept }}); err != nil {
		t.Fatal(err)
	}
	posted := "Posted"
	if g, err = p.UpdateGrn(ctx, g.ID, nil, nil, nil, nil, &posted, nil, nil, nil, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	return g
}

// Plan P3: a posted receipt of services is reversed, not returned. The order
// and budget go back, finance is told (return.posted, kind receipt_reversal,
// no lines), and the receipt is kept as Reversed and final.
func TestServiceReceiptIsReversed(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetOutbox(outbox.NewStore(p.pool))
	f, lines := servicePO(t, p, ctx)
	svc := lines[1]
	g := postService(t, p, ctx, f, svc, 1)
	before := readReceiptState(t, p, ctx, f)
	if before.spent != 1000 || before.qty[1] != 1 {
		t.Fatalf("after posting: %+v", before)
	}

	if _, err := p.ReverseServiceReceipt(ctx, g.ID, " ", "boss@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no reason: %v", err)
	}
	goods, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReverseServiceReceipt(ctx, goods.ID, "wrong", "boss@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("goods receipt reversed: %v", err)
	}

	out, err := p.ReverseServiceReceipt(ctx, g.ID, "Work not done", "boss@x")
	if err != nil {
		t.Fatalf("reverse: %v", err)
	}
	if out.Status != GrnReversed {
		t.Fatalf("status %q", out.Status)
	}
	after := readReceiptState(t, p, ctx, f)
	// The goods receipt (1 × 100) stays; the service's 1000 goes back to committed.
	if after.spent != 100 || after.qty[1] != 0 || after.committed != before.committed+1000-100 {
		t.Fatalf("after reversing: %+v (before %+v)", after, before)
	}
	var by, why string
	if err := p.pool.QueryRow(ctx, `SELECT reversed_by, reversal_reason FROM grns WHERE id::text = $1 AND reversed_at IS NOT NULL`, g.ID).Scan(&by, &why); err != nil || by != "boss@x" || why != "Work not done" {
		t.Fatalf("who and why: %q %q %v", by, why, err)
	}

	if grns, err := p.ListGrns(ctx, 100, 0, g.ID); err != nil || len(grns) != 1 || grns[0].ReversedBy != "boss@x" || grns[0].ReversalReason != "Work not done" || grns[0].ReversedAt == "" {
		t.Fatalf("list shows the reversal: %+v %v", grns, err)
	}
	var amount, stock, kind, po string
	var hasLines bool
	if err := p.pool.QueryRow(ctx, `
		SELECT payload->'data'->>'amount', payload->'data'->>'inventory_value', payload->'data'->>'kind', payload->'data'->>'po_id', COALESCE(jsonb_array_length(payload->'data'->'lines'), 0) > 0
		FROM procurement_event_outbox WHERE event_type = 'procurement.return.posted' AND payload->'data'->>'grn_id' = $1`, g.ID).
		Scan(&amount, &stock, &kind, &po, &hasLines); err != nil {
		t.Fatal(err)
	}
	if amount != "1000.00" || stock != "0.00" || kind != "receipt_reversal" || po != f.poID || hasLines {
		t.Fatalf("event: amount %s stock %s kind %s po %s lines %v", amount, stock, kind, po, hasLines)
	}

	// Reversed is final.
	if _, err := p.ReverseServiceReceipt(ctx, g.ID, "again", "boss@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reversed twice: %v", err)
	}
	notes := "x"
	if _, err := p.UpdateGrn(ctx, g.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, &notes, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reversed receipt edited: %v", err)
	}
	if err := p.DeleteGrn(ctx, g.ID, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reversed receipt deleted: %v", err)
	}

	// Setting Reversed by hand skips finance; only the action may.
	rev := GrnReversed
	if _, err := p.UpdateGrn(ctx, goods.ID, nil, nil, nil, nil, &rev, nil, nil, nil, nil, nil, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("status set to Reversed by hand: %v", err)
	}
}

// Once an invoice for the order is recorded, Finance's credit note is the
// correction, not a reversal.
func TestServiceReceiptReversalRefusedOnceInvoiced(t *testing.T) {
	p, ctx := testProcurement(t)
	f, lines := servicePO(t, p, ctx)
	g := postService(t, p, ctx, f, lines[1], 1)
	if _, err := p.pool.Exec(ctx, `INSERT INTO invoices (invoice_no, vendor_id, po_id, amount, currency, status, invoice_date)
		VALUES ('REV-' || substr(md5(random()::text), 1, 8), $1::uuid, $2::uuid, 1000, 'UGX', 'Pending', CURRENT_DATE)`, f.vendorID, f.poID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReverseServiceReceipt(ctx, g.ID, "Work not done", "boss@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("invoiced receipt reversed: %v", err)
	}
	var st string
	if err := p.pool.QueryRow(ctx, `SELECT status FROM grns WHERE id::text = $1`, g.ID).Scan(&st); err != nil || st != "Posted" {
		t.Fatalf("status after refusal: %q %v", st, err)
	}
}

// A posted receipt is final: Finance accrued it and the warehouse took its
// goods in. It is not un-posted, cancelled or deleted, and what they booked
// (supplier, order, date, store) does not change. Notes still can, and a
// form sending the whole record back unchanged still saves.
func TestPostedReceiptIsFinal(t *testing.T) {
	p, ctx := testProcurement(t)
	f := receivedOrder(t, p, ctx, 10, 10)
	refused := func(what, want string, err error) {
		t.Helper()
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	upd := func(vendor, po *string, date **time.Time, status, warehouse, notes *string) error {
		_, err := p.UpdateGrn(ctx, f.grnID, vendor, po, date, nil, status, nil, nil, nil, warehouse, notes, "t")
		return err
	}
	str := func(s string) *string { return &s }
	refused("un-post", "cannot be un-posted", upd(nil, nil, nil, str("Draft"), nil, nil))
	refused("cancel", "cannot be un-posted", upd(nil, nil, nil, str("cancelled"), nil, nil))
	refused("delete", "cannot be deleted", p.DeleteGrn(ctx, f.grnID, "t"))
	refused("supplier", "supplier", upd(str("00000000-0000-0000-0000-000000000001"), nil, nil, nil, nil, nil))
	refused("order", "order", upd(nil, str(""), nil, nil, nil, nil))
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	oldp := &old
	refused("date", "receipt date", upd(nil, nil, &oldp, nil, nil, nil))
	refused("store", "store", upd(nil, nil, nil, nil, str("SOMEWHERE-ELSE"), nil))

	var vendor, po, wh string
	var day time.Time
	if err := p.pool.QueryRow(ctx, `SELECT vendor_id::text, po_id::text, COALESCE(warehouse, ''), received_date FROM grns WHERE id = $1`, f.grnID).
		Scan(&vendor, &po, &wh, &day); err != nil {
		t.Fatal(err)
	}
	dayp := &day
	if err := upd(&vendor, &po, &dayp, str("posted"), &wh, str("delivery note 42")); err != nil {
		t.Fatalf("notes with the rest unchanged: %v", err)
	}
	var status, notes string
	if err := p.pool.QueryRow(ctx, `SELECT status, COALESCE(notes, '') FROM grns WHERE id = $1`, f.grnID).Scan(&status, &notes); err != nil {
		t.Fatal(err)
	}
	if status != "Posted" || notes != "delivery note 42" {
		t.Fatalf("after notes edit: %s %q", status, notes)
	}
	if s := readReceiptState(t, p, ctx, f.p3Fixture); s.qty[0] != 10 || s.spent != 1000 {
		t.Fatalf("refusals changed the order: %+v", s)
	}
}
