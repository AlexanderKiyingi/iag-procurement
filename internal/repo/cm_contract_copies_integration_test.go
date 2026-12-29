package repo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Database-backed coverage for migration 053: copies of Contract Management's
// contracts. Requires TEST_DATABASE_URL.
func cmText(s string) *string { return &s }

func TestCMContractCopies(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	p.SetApprovalThreshold(1_000_000_000)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	party := uuid.NewString()
	v, err := p.CreateVendor(ctx, "Matovu "+uuid.NewString()[:6], "", "Works", "", "", "", "UG", "", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE vendors SET party_id = $2::uuid WHERE id::text = $1`, v.ID, party); err != nil {
		t.Fatal(err)
	}
	get := func(id string) *models.Contract {
		t.Helper()
		c, err := p.GetContract(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Matched by supplier party; CM's terms copied; listed with procurement's own.
	cm := "GCT-" + uuid.NewString()[:8]
	in := CMContractCopy{
		ContractID: cm, Number: "IAG/WRK/2026/" + cm[4:8], Name: "Perimeter wall", Contractor: "Someone else's name",
		PartyID: party, StartDate: "2026-01-01", EndDate: "2099-12-31", Value: 50_000_000, Currency: "ugx",
		Status: "Active", UpdatedAt: t0,
	}
	id, changed, err := p.UpsertCMContractCopy(ctx, in)
	if err != nil || !changed {
		t.Fatalf("copy: %v %v", changed, err)
	}
	c := get(id)
	if c.Source != SourceContractManagement || c.VendorID != v.ID || c.Title != "Perimeter wall" ||
		c.Currency != "UGX" || c.Value != 50_000_000 || c.Status != "Active" || c.StartDate != "2026-01-01" ||
		c.CMContractID != cm || c.CMContractNumber != in.Number || c.CMPartyID != party {
		t.Fatalf("copy = %+v", c)
	}
	list, err := p.ListContracts(ctx, 500, 0, in.Number)
	if err != nil || len(list) != 1 || list[0].ID != id || list[0].Source != SourceContractManagement {
		t.Fatalf("list = %+v, %v", list, err)
	}

	// The same event again changes nothing new; a newer one updates in place;
	// an older one arriving late is ignored.
	if id2, _, err := p.UpsertCMContractCopy(ctx, in); err != nil || id2 != id {
		t.Fatalf("repeat: %s %v", id2, err)
	}
	in.Value, in.EndDate, in.UpdatedAt = 60_000_000, "with in 5 days", t0.Add(time.Hour)
	if _, changed, err := p.UpsertCMContractCopy(ctx, in); err != nil || !changed {
		t.Fatalf("newer: %v %v", changed, err)
	}
	if c := get(id); c.Value != 60_000_000 || c.EndDate != "" {
		t.Fatalf("after newer: value %v end %q (free-text dates are dropped)", c.Value, c.EndDate)
	}
	// The contract manager's name follows; an event without one (an older
	// Contract Management) leaves it, and a blank one clears it.
	for i, step := range []struct {
		send *string
		want string
	}{{cmText(" Ann Akello "), "Ann Akello"}, {nil, "Ann Akello"}, {cmText(""), ""}, {cmText("Ben Okot"), "Ben Okot"}} {
		in.ManagerName, in.UpdatedAt = step.send, in.UpdatedAt.Add(time.Minute)
		if _, _, err := p.UpsertCMContractCopy(ctx, in); err != nil {
			t.Fatal(err)
		}
		if got := get(id).CMManagerName; got != step.want {
			t.Fatalf("manager step %d = %q, want %q", i, got, step.want)
		}
	}
	// Payments: none until sent, the newest kept, one without them leaves them.
	if get(id).CMPayments != nil {
		t.Fatal("payments before any were sent")
	}
	position := func(at time.Time, paid float64) *models.CMPaymentPosition {
		return &models.CMPaymentPosition{
			AsOf:       at.Format(time.RFC3339Nano),
			Currencies: []models.CMCurrencyPayment{{Currency: "UGX", Value: 60_000_000, Authorized: 900, Paid: paid, RetentionHeld: 100}},
			Payments:   []models.CMPayment{{PaymentID: "p1", Milestone: "Slab", Currency: "UGX", Amount: 1000, RetentionAmount: 100, Payable: 900, Status: "Authorized"}},
		}
	}
	for i, step := range []struct {
		send *models.CMPaymentPosition
		want float64
	}{{position(t0, 0), 0}, {position(t0.Add(time.Minute), 900), 900}, {position(t0, 1), 900}, {nil, 900}} {
		in.Payments = step.send // the contract itself has not changed
		if _, _, err := p.UpsertCMContractCopy(ctx, in); err != nil {
			t.Fatal(err)
		}
		got := get(id).CMPayments
		if got == nil || got.Currencies[0].Paid != step.want || got.Currencies[0].RetentionHeld != 100 || got.Payments[0].Milestone != "Slab" {
			t.Fatalf("payments step %d = %+v, want paid %v", i, got, step.want)
		}
	}
	first := in
	first.ContractID, first.Number, first.PartyID = cm+"-B", in.Number+"-B", ""
	if other, _, err := p.UpsertCMContractCopy(ctx, first); err != nil || get(other).CMManagerName != "Ben Okot" {
		t.Fatalf("new copy's manager: %v", err)
	}
	stale := in
	stale.Value, stale.UpdatedAt = 1, t0
	if _, changed, err := p.UpsertCMContractCopy(ctx, stale); err != nil || changed {
		t.Fatalf("stale: %v %v", changed, err)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM contracts WHERE cm_contract_id = $1`, cm).Scan(&n)
	if n != 1 || get(id).Value != 60_000_000 {
		t.Fatalf("rows %d value %v", n, get(id).Value)
	}

	// Procurement cannot change CM's terms, delete the copy or move its link;
	// it can save the record back unchanged and edit its own fields.
	newTitle, notes := "Renamed", "Gate 2 only"
	if _, err := p.UpdateContract(ctx, id, nil, &newTitle, nil, nil, nil, nil, nil, nil, nil, "u"); !errors.Is(err, ErrConflict) {
		t.Fatalf("title change err = %v", err)
	}
	c = get(id)
	sameTitle, sameCur, sameStatus, sameValue := c.Title, "ugx", c.Status, c.Value
	if got, err := p.UpdateContract(ctx, id, nil, &sameTitle, nil, nil, &sameValue, &sameCur, &sameStatus, nil, &notes, "u"); err != nil || got.Notes != notes {
		t.Fatalf("unchanged save: %+v %v", got, err)
	}
	if err := p.DeleteContract(ctx, id, "u"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete err = %v", err)
	}
	if _, err := p.SetContractCMLink(ctx, id, "other", "X", "u"); !errors.Is(err, ErrConflict) {
		t.Fatalf("relink err = %v", err)
	}

	// No supplier match: still listed, no orders until one is picked; a
	// supplier picked by hand survives later syncs without a party.
	cm2 := "GCT-" + uuid.NewString()[:8]
	id2, _, err := p.UpsertCMContractCopy(ctx, CMContractCopy{
		ContractID: cm2, Number: "N2-" + cm2, Name: "Roofing", Contractor: "Nobody Ltd " + cm2,
		StartDate: "2020-01-01", EndDate: "2099-12-31", Value: 10, Currency: "UGX", Status: "Active", UpdatedAt: t0,
	})
	if err != nil || get(id2).VendorID != "" {
		t.Fatalf("unmatched: %v %+v", err, get(id2))
	}
	if err := assertPOContract(ctx, pool, id2, v.ID, "UGX", time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("order on a copy with no supplier: %v", err)
	}
	vid := v.ID
	if _, err := p.UpdateContract(ctx, id2, &vid, nil, nil, nil, nil, nil, nil, nil, nil, "u"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.UpsertCMContractCopy(ctx, CMContractCopy{ContractID: cm2, Number: "N2-" + cm2, Name: "Roofing",
		Contractor: "Nobody Ltd " + cm2, Value: 10, Currency: "UGX", Status: "Active", UpdatedAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := get(id2).VendorID; got != v.ID {
		t.Fatalf("hand-picked supplier lost: %q", got)
	}
	// CM's states for a contract not in force refuse orders.
	if _, _, err := p.UpsertCMContractCopy(ctx, CMContractCopy{ContractID: cm2, Number: "N2-" + cm2, Name: "Roofing",
		Value: 10, Currency: "UGX", Status: "Suspended", UpdatedAt: t0.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := assertPOContract(ctx, pool, id2, v.ID, "UGX", time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("order on a suspended copy: %v", err)
	}

	// Removed in CM: deleted here when nothing was ordered against it.
	if err := p.RemoveCMContractCopy(ctx, cm2); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GetContract(ctx, id2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed copy still there: %v", err)
	}
	if err := p.RemoveCMContractCopy(ctx, "never-copied"); err != nil {
		t.Fatalf("unknown removal: %v", err)
	}
}
