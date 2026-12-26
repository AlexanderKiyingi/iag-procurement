package repo

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// An approved order may not keep its approval when what was approved changes.
// Requires TEST_DATABASE_URL.

type envelope struct{ committed, spent, remaining float64 }

func readEnvelope(t *testing.T, p *Procurement, ctx context.Context, budgetID string) (e envelope) {
	t.Helper()
	if err := p.pool.QueryRow(ctx, `SELECT committed, spent, remaining FROM budgets WHERE id = $1`, budgetID).
		Scan(&e.committed, &e.spent, &e.remaining); err != nil {
		t.Fatal(err)
	}
	return
}

func wantCommitted(t *testing.T, p *Procurement, ctx context.Context, budgetID string, want float64) {
	t.Helper()
	if e := readEnvelope(t, p, ctx, budgetID); math.Abs(e.committed-want) > 0.01 || math.Abs(e.remaining-(10_000_000-want-e.spent)) > 0.01 {
		t.Fatalf("envelope = %+v, want committed %.2f", e, want)
	}
}

func lastAudit(t *testing.T, p *Procurement, ctx context.Context, target string) string {
	t.Helper()
	var d string
	if err := p.pool.QueryRow(ctx, `SELECT detail FROM audit_entries WHERE target = $1 ORDER BY id DESC LIMIT 1`, target).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestApprovedPOChangesNeedReapproval(t *testing.T) {
	p, ctx := testProcurement(t)
	cur := "X" + strings.ToUpper(uuid.NewString()[:5])
	if err := p.UpsertFXRate(ctx, cur, "", 4000, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	vendor2, err := p.CreateVendor(ctx, "Second "+uuid.NewString(), "", "Supplies", "", "", "", "UG", "", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	net60 := "NET60"

	cases := map[string]struct {
		patch  func(f p3Fixture) (*models.Po, error)
		reopen bool
		audit  string
	}{
		"supplier": {func(f p3Fixture) (*models.Po, error) {
			return p.UpdatePurchaseOrder(ctx, f.poID, &vendor2.ID, nil, nil, nil, nil, nil, nil, nil, "t")
		}, true, "supplier "},
		"currency": {func(f p3Fixture) (*models.Po, error) {
			return p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, &cur, nil, nil, nil, nil, nil, "t")
		}, true, "currency UGX → " + cur},
		"lines with the same total": {func(f p3Fixture) (*models.Po, error) {
			l := []models.PoLine{{ItemID: f.items[0], Qty: 4, Price: 50}}
			return p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, &l, nil, "t")
		}, true, "lines changed"},
		"agreed terms": {func(f p3Fixture) (*models.Po, error) {
			return p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, nil, nil, "t", POPaymentTerms{Terms: &net60})
		}, true, `payment terms "NET30" → "NET60"`},
		"title only": {func(f p3Fixture) (*models.Po, error) {
			title := "Renamed"
			return p.UpdatePurchaseOrder(ctx, f.poID, nil, &title, nil, nil, nil, nil, nil, nil, "t")
		}, false, "purchase order updated"},
		"every field re-sent unchanged": {func(f p3Fixture) (*models.Po, error) {
			ugx, net30, approved := "ugx", "NET30", "Approved"
			l := []models.PoLine{{ItemID: f.items[0], Qty: 2, Price: 100}}
			return p.UpdatePurchaseOrder(ctx, f.poID, &f.vendorID, nil, &ugx, &approved, nil, &f.budgetID, &l, nil, "t", POPaymentTerms{Terms: &net30})
		}, false, "purchase order updated"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := p3PO(t, p, ctx, [2]float64{2, 100})
			net30 := "NET30"
			// Recording terms where there were none does not reopen approval.
			po, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, nil, nil, "t", POPaymentTerms{Terms: &net30})
			if err != nil || po.Status != "Approved" {
				t.Fatalf("first terms: %+v %v", po, err)
			}
			po, err = c.patch(f)
			if err != nil {
				t.Fatal(err)
			}
			want := "Approved"
			if c.reopen {
				want = "Pending Approval"
			}
			if po.Status != want {
				t.Fatalf("status = %s, want %s", po.Status, want)
			}
			if d := lastAudit(t, p, ctx, f.poID); !strings.Contains(d, c.audit) || strings.Contains(d, "sent back") != c.reopen {
				t.Fatalf("audit = %q", d)
			}
			base := 200.0
			if name == "currency" {
				base = 800_000 // at the new currency's rate, not the frozen UGX 1:1
			}
			wantCommitted(t, p, ctx, f.budgetID, base)
			cancelled := "Cancelled"
			if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, &cancelled, nil, nil, nil, nil, "t"); err != nil {
				t.Fatal(err)
			}
			wantCommitted(t, p, ctx, f.budgetID, 0)
		})
	}
}

func TestPOBudgetChangeMovesTheCommitment(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "hard") // written for a hard stop
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 100})
	b2, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 10_000_000, f.dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	// Budget and total together: the new envelope holds the new total only.
	l := []models.PoLine{{ItemID: f.items[0], Qty: 3, Price: 100}}
	po, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, &b2.ID, &l, nil, "t")
	if err != nil || po.Status != "Pending Approval" {
		t.Fatalf("%+v %v", po, err)
	}
	wantCommitted(t, p, ctx, f.budgetID, 0)
	wantCommitted(t, p, ctx, b2.ID, 300)

	// A budget without the room refuses, and leaves everything as it was.
	small, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 10, f.dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, &small.ID, nil, nil, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("over budget: %v", err)
	}
	wantCommitted(t, p, ctx, b2.ID, 300)

	// Cancelling in the same request as a budget change books nothing.
	cancelled := "Cancelled"
	if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, &cancelled, nil, &f.budgetID, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	wantCommitted(t, p, ctx, f.budgetID, 0)
	wantCommitted(t, p, ctx, b2.ID, 0)
	// Resubmitting books it once.
	pending := "Pending Approval"
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Rejected' WHERE id = $1`, f.poID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, &pending, nil, &b2.ID, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
	wantCommitted(t, p, ctx, f.budgetID, 0)
	wantCommitted(t, p, ctx, b2.ID, 300)
}

func TestReceivedPOKeepsSupplierCurrencyAndBudget(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 100})
	other := p3PO(t, p, ctx, [2]float64{1, 1})
	if _, err := p.CreateGrn(ctx, f.vendorID, &f.poID, "r", "Posted", nil,
		[]models.GrnLine{{ItemID: f.items[0], Qty: 1, UnitPrice: 100}}, false, "", "", "", "t"); err != nil {
		t.Fatal(err)
	}
	usd := "USD"
	for name, call := range map[string]func() error{
		"supplier": func() error {
			_, err := p.UpdatePurchaseOrder(ctx, f.poID, &other.vendorID, nil, nil, nil, nil, nil, nil, nil, "t")
			return err
		},
		"currency": func() error {
			_, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, &usd, nil, nil, nil, nil, nil, "t")
			return err
		},
		"budget": func() error {
			_, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, &other.budgetID, nil, nil, "t")
			return err
		},
	} {
		if err := call(); !errors.Is(err, ErrConflict) {
			t.Errorf("%s after receipt: %v", name, err)
		}
	}
	// Re-sending the same values with a new title still works.
	title, ugx := "Renamed", "UGX"
	if _, err := p.UpdatePurchaseOrder(ctx, f.poID, &f.vendorID, &title, &ugx, nil, nil, &f.budgetID, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
}

func TestAutoApprovalThresholdIsInBaseCurrency(t *testing.T) {
	t.Setenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL", "hard") // written for a hard stop
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{1, 1})
	p.SetApprovalThreshold(5000)
	cur := "X" + strings.ToUpper(uuid.NewString()[:5])
	if err := p.UpsertFXRate(ctx, cur, "", 4000, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		currency string
		price    float64
		want     string
	}{{"UGX", 4000, "Approved"}, {cur, 4000, "Pending Approval"}, {cur, 1, "Approved"}} {
		po, err := p.CreatePurchaseOrder(ctx, f.vendorID, "T", c.currency, f.budgetID, "", nil,
			[]models.PoLine{{ItemID: f.items[0], Qty: 1, Price: c.price}}, "t")
		if c.price == 4000 && c.currency == cur {
			if !errors.Is(err, ErrInvalidArgument) { // 16M against a 10M budget
				t.Fatalf("expected the budget to refuse: %v", err)
			}
			po, err = p.CreatePurchaseOrder(ctx, f.vendorID, "T", c.currency, f.budgetID, "", nil,
				[]models.PoLine{{ItemID: f.items[0], Qty: 1, Price: 2}}, "t")
		}
		if err != nil || po.Status != c.want {
			t.Errorf("%s %.0f: %+v %v", c.currency, c.price, po, err)
		}
	}
}
