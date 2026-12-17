package repo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Requires TEST_DATABASE_URL; skipped otherwise.
func TestBuyerQuoteCorrectAndWithdraw(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	actor := "buyer-" + uuid.NewString()
	f := tenderSetup(t, p, ctx, 2)
	unsealed := false
	rfq, err := p.CreateRfq(ctx, RfqInput{Title: "Corrections " + uuid.NewString(), RequisitionID: f.reqID,
		Invited: f.vendors, Sealed: &unsealed, Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 2}}}, actor)
	if err != nil {
		t.Fatalf("rfq: %v", err)
	}
	line := rfq.Lines[0].ID
	q, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 100}}}, actor)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}

	// A second buyer quote for the same supplier is refused.
	if _, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 90}}}, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v, want conflict", err)
	}

	// Correct the price; the supplier cannot change.
	fixed, err := p.UpdateRfqQuote(ctx, rfq.ID, q.ID, QuoteInput{Currency: "UGX", Notes: "typo fixed",
		Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 110}}}, actor)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if fixed.Amount == nil || *fixed.Amount != 220 || fixed.Notes != "typo fixed" || fixed.VendorID != f.vendors[0] {
		t.Fatalf("update returned %+v", fixed)
	}
	if _, err := p.UpdateRfqQuote(ctx, rfq.ID, q.ID, QuoteInput{VendorID: f.vendors[1],
		Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 1}}}, actor); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("vendor swap: %v", err)
	}
	quotes, _ := p.ListRfqQuotes(ctx, rfq.ID)
	if len(quotes) != 1 {
		t.Fatalf("quotes after edit = %d, want 1", len(quotes))
	}

	// A supplier's own portal quote is not the buyer's to change.
	if _, err := p.SubmitVendorQuote(ctx, f.vendors[1], rfq.ID, QuoteInput{Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 95}}}, "supplier@x"); err != nil {
		t.Fatalf("portal quote: %v", err)
	}
	var portalID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM rfq_quotes WHERE rfq_id::text = $1 AND submitted_by = 'vendor'`, rfq.ID).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	if err := p.WithdrawRfqQuote(ctx, rfq.ID, portalID, "", actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdraw portal quote: %v, want conflict", err)
	}
	if _, err := p.UpdateRfqQuote(ctx, rfq.ID, portalID, QuoteInput{Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 1}}}, actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("edit portal quote: %v, want conflict", err)
	}

	// Withdraw the buyer quote; it is gone and audited, and a new one may follow.
	if err := p.WithdrawRfqQuote(ctx, rfq.ID, q.ID, "entered against the wrong supplier", actor); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if err := p.WithdrawRfqQuote(ctx, rfq.ID, q.ID, "", actor); !errors.Is(err, ErrNotFound) {
		t.Fatalf("withdraw again: %v, want not found", err)
	}
	var audited int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_entries WHERE action = 'quote.withdrawn' AND target = $1`, q.ID).Scan(&audited)
	if audited != 1 {
		t.Fatalf("audit rows = %d", audited)
	}
	if _, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: line, UnitPrice: 105}}}, actor); err != nil {
		t.Fatalf("re-record: %v", err)
	}

	// Once the RFQ is past its due date nothing changes.
	if _, err := pool.Exec(ctx, `UPDATE rfqs SET due_date = $2 WHERE id::text = $1`, rfq.ID, time.Now().AddDate(0, 0, -2)); err != nil {
		t.Fatal(err)
	}
	var latest string
	_ = pool.QueryRow(ctx, `SELECT id::text FROM rfq_quotes WHERE rfq_id::text = $1 AND submitted_by = 'buyer'`, rfq.ID).Scan(&latest)
	if err := p.WithdrawRfqQuote(ctx, rfq.ID, latest, "", actor); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdraw after due: %v, want conflict", err)
	}
}

func TestDeleteFXRate(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	day := time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC)
	cur := "Z" + uuid.NewString()[:2]
	if err := p.UpsertFXRate(ctx, cur, "", 3700, day); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteFXRate(ctx, cur, "", day); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := p.DeleteFXRate(ctx, cur, "", day); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete again: %v, want not found", err)
	}
	if err := p.DeleteFXRate(ctx, "", "", day); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no currency: %v", err)
	}
}
