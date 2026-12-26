package repo

import (
	"context"
	"errors"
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
