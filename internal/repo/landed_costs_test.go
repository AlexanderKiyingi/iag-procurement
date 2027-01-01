package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/models"
)

func TestShareOutAlwaysAddsUp(t *testing.T) {
	d := decimal.RequireFromString
	for _, c := range []struct{ total, weights, want string }{
		{"100", "1 1 1", "33.34 33.33 33.33"},
		{"100", "1 3", "25 75"},
		{"0.01", "5 7 1", "0 0.01 0"},
		{"50", "0 2", "0 50"},
		{"50", "0 0", "0 0"},
	} {
		var weights []decimal.Decimal
		for _, w := range strings.Fields(c.weights) {
			weights = append(weights, d(w))
		}
		var got []string
		for _, s := range shareOut(d(c.total), weights) {
			got = append(got, s.String())
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s over %s = %v, want %s", c.total, c.weights, got, c.want)
		}
	}
}

// landedFixture is a posted receipt of two items: 10 at 100 and 30 at 100.
func landedFixture(t *testing.T) (*Procurement, context.Context, p3Fixture, string) {
	p, ctx := outboxProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{10, 100}, [2]float64{30, 100})
	g, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 10}, models.GrnLine{ItemID: f.items[1], Qty: 30})
	if err != nil {
		t.Fatal(err)
	}
	return p, ctx, f, g.ID
}

func freight(grnID string, amount float64) LandedCostInput {
	return LandedCostInput{GrnIDs: []string{grnID}, Charges: []LandedCostChargeInput{{Description: "Freight", Amount: amount}}}
}

func shareAmounts(l *LandedCost) (out []float64) {
	for _, s := range l.Shares {
		out = append(out, s.Amount)
	}
	return
}

func TestLandedCostFromDraftToCancelled(t *testing.T) {
	p, ctx, f, grn := landedFixture(t)
	in := freight(grn, 300)
	in.Charges = append(in.Charges, LandedCostChargeInput{Description: "Duty", VendorID: f.vendorID, Reference: "E-77", Amount: 100})
	l, err := p.CreateLandedCost(ctx, in, "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	if got := shareAmounts(l); l.Total != 400 || len(got) != 2 || got[0] != 100 || got[1] != 300 || l.Shares[0].PerUnit != 10 || l.Shares[1].Value != 3000 {
		t.Fatalf("%+v", l)
	}
	if !strings.HasPrefix(l.DocNo, "LC-") || len(l.Charges) != 2 || l.Charges[1].VendorName == "" || l.Receipts[0].GrnNo == "" {
		t.Fatalf("%+v", l)
	}

	// Saving again replaces it all.
	if l, err = p.UpdateLandedCost(ctx, l.ID, freight(grn, 80), "clerk@x"); err != nil || l.Total != 80 || len(l.Charges) != 1 || l.Shares[0].Amount != 20 {
		t.Fatalf("%+v %v", l, err)
	}

	if l, err = p.PostLandedCost(ctx, l.ID, "boss@x"); err != nil || l.Status != LandedCostPosted || l.PostedBy != "boss@x" {
		t.Fatalf("%+v %v", l, err)
	}
	if _, err := p.PostLandedCost(ctx, l.ID, "boss@x"); !errors.Is(err, ErrConflict) {
		t.Errorf("posted twice: %v", err)
	}
	if _, err := p.UpdateLandedCost(ctx, l.ID, freight(grn, 1), "clerk@x"); !errors.Is(err, ErrConflict) {
		t.Errorf("edited after posting: %v", err)
	}
	sent := outboxPayloads(t, p, ctx, events.TypeLandedCostPosted, l.ID)
	if len(sent) != 1 || sent[0]["currency"] != "UGX" || sent[0]["amount"] != "80.00" {
		t.Fatalf("%v", sent)
	}
	body, _ := json.Marshal(sent[0]["receipts"])
	var receipts []events.LandedCostReceipt
	if err := json.Unmarshal(body, &receipts); err != nil || len(receipts) != 1 || receipts[0].GrnID != grn || receipts[0].Lines[1].Amount != "60.00" {
		t.Fatalf("%s", body)
	}

	// The warehouse answers; a second copy and a late one change nothing.
	answer := LandedCostOutcome{LandedCostID: l.ID, GrnID: grn, Outcome: "applied", StockAmount: decimal.NewFromInt(50), UsedAmount: decimal.NewFromInt(30)}
	if err := p.RecordLandedCostOutcome(ctx, answer); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CancelLandedCost(ctx, l.ID, " ", "boss@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("cancelled with no reason: %v", err)
	}
	if l, err = p.CancelLandedCost(ctx, l.ID, "billed twice", "boss@x"); err != nil || l.Status != LandedCostCancelled || l.CancelReason != "billed twice" {
		t.Fatalf("%+v %v", l, err)
	}
	if n := len(outboxPayloads(t, p, ctx, events.TypeLandedCostCancelled, l.ID)); n != 1 {
		t.Errorf("%d cancellations sent", n)
	}
	for _, o := range []string{"reversed", "applied"} {
		answer.Outcome, answer.StockAmount = o, decimal.NewFromInt(-50)
		if err := p.RecordLandedCostOutcome(ctx, answer); err != nil {
			t.Fatal(err)
		}
	}
	list, err := p.ListLandedCosts(ctx, "cancelled", grn, 10, 0)
	if err != nil || len(list) != 1 || list[0].Receipts[0].Outcome != "reversed" || list[0].Receipts[0].StockAmount != 50 || list[0].Receipts[0].UsedAmount != 30 {
		t.Fatalf("%+v %v", list, err)
	}
}

// A cancelled draft never reached the warehouse, so nothing is sent.
func TestCancellingADraftSendsNothing(t *testing.T) {
	p, ctx, _, grn := landedFixture(t)
	l, err := p.CreateLandedCost(ctx, freight(grn, 300), "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	if l, err = p.CancelLandedCost(ctx, l.ID, "", "clerk@x"); err != nil || l.Status != LandedCostCancelled {
		t.Fatalf("%+v %v", l, err)
	}
	if n := len(outboxPayloads(t, p, ctx, events.TypeLandedCostCancelled, l.ID)); n != 0 {
		t.Errorf("%d cancellations sent", n)
	}
}

func TestLandedCostInAnotherCurrency(t *testing.T) {
	p, ctx, _, grn := landedFixture(t)
	in := freight(grn, 10)
	in.Charges[0].Currency = "ZZZ"
	if _, err := p.CreateLandedCost(ctx, in, "clerk@x"); !errors.Is(err, ErrNoFXRate) {
		t.Fatalf("no rate on file: %v", err)
	}
	in.Charges[0].FXRate = 3700
	l, err := p.CreateLandedCost(ctx, in, "clerk@x")
	if err != nil || l.Total != 37000 || l.Charges[0].BaseAmount != 37000 || l.Charges[0].Amount != 10 {
		t.Fatalf("%+v %v", l, err)
	}
}

// Goods gone back to the supplier carry none of the cost, even when they went
// back after the draft was saved.
func TestLandedCostLeavesOutReturnedGoods(t *testing.T) {
	p, ctx, f, grn := landedFixture(t)
	l, err := p.CreateLandedCost(ctx, freight(grn, 300), "clerk@x")
	if err != nil {
		t.Fatal(err)
	}
	rf := returnFixture{p3Fixture: f, grnID: grn}
	if err := p.pool.QueryRow(ctx, `SELECT id FROM grn_lines WHERE grn_id::text = $1 AND item_id::text = $2`, grn, f.items[1]).Scan(&rf.lineID); err != nil {
		t.Fatal(err)
	}
	sendReturn(t, p, ctx, rf, 20, "close")
	if l, err = p.PostLandedCost(ctx, l.ID, "boss@x"); err != nil {
		t.Fatal(err)
	}
	if got := shareAmounts(l); got[0] != 150 || got[1] != 150 || l.Shares[1].Qty != 10 {
		t.Fatalf("%+v", l.Shares)
	}
}

func TestLandedCostRefusals(t *testing.T) {
	p, ctx, f, grn := landedFixture(t)
	draft, err := receive(p, ctx, p3PO(t, p, ctx, [2]float64{1, 10}), "Draft")
	if err != nil {
		t.Logf("no draft receipt: %v", err)
	}
	with := func(change func(*LandedCostInput)) LandedCostInput {
		in := freight(grn, 300)
		change(&in)
		return in
	}
	cases := map[string]LandedCostInput{
		"choose at least one": with(func(in *LandedCostInput) { in.GrnIDs = nil }),
		"add at least one":    with(func(in *LandedCostInput) { in.Charges = nil }),
		"what each cost":      with(func(in *LandedCostInput) { in.Charges[0].Description = " " }),
		"more than zero":      with(func(in *LandedCostInput) { in.Charges[0].Amount = -5 }),
		"by value or by":      with(func(in *LandedCostInput) { in.Basis = "luck" }),
		"could not be found":  with(func(in *LandedCostInput) { in.GrnIDs = []string{"nope"} }),
	}
	if draft != nil {
		cases["is not posted"] = with(func(in *LandedCostInput) { in.GrnIDs = []string{draft.ID} })
	}
	for want, in := range cases {
		if _, err := p.CreateLandedCost(ctx, in, "t"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if _, err := p.pool.Exec(ctx, `UPDATE items SET uom = 'kg' WHERE id::text = $1`, f.items[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateLandedCost(ctx, with(func(in *LandedCostInput) { in.Basis = "quantity" }), "t"); err == nil || !strings.Contains(err.Error(), "different units") {
		t.Errorf("mixed units shared by quantity: %v", err)
	}
}

// The warehouse values stock in the base currency, so it needs the rate.
func TestReceiptInAnotherCurrencyCarriesItsRate(t *testing.T) {
	p, ctx := outboxProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{10, 5})
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET currency = 'USD', fx_rate_to_base = 3700, fx_rate_stamped_at = now() WHERE id::text = $1`, f.poID); err != nil {
		t.Fatal(err)
	}
	g, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 10})
	if err != nil {
		t.Fatal(err)
	}
	sent := outboxPayloads(t, p, ctx, events.TypeGrnPosted, g.ID)
	if len(sent) != 1 || sent[0]["currency"] != "USD" || sent[0]["fx_rate_to_base"] != 3700.0 {
		t.Fatalf("%v", sent)
	}
	l, err := p.CreateLandedCost(ctx, freight(g.ID, 1000), "t")
	if err != nil || l.Shares[0].Value != 185000 {
		t.Fatalf("%+v %v", l, err)
	}
}
