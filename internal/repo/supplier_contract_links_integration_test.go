package repo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Database-backed coverage for migration 049. Requires TEST_DATABASE_URL.
func TestPurchaseOrderAgainstSupplierContract(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	p.SetApprovalThreshold(1_000_000_000)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "SC-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	vendor := func() string {
		v, err := p.CreateVendor(ctx, "SC vendor "+uuid.NewString()[:6], "", "Works", "", "", "", "UG", "", 0, "Active", "t")
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	v1, v2 := vendor(), vendor()
	day := func(s string) *time.Time { d, _ := time.Parse("2006-01-02", s); return &d }
	ct, err := p.CreateContract(ctx, v1, "Cement supply", day("2020-01-01"), day("2099-12-31"), 1_000_000, "UGX", "Active", 0, "", "t")
	if err != nil {
		t.Fatal(err)
	}
	item, err := p.CreateItem(ctx, "SKU-"+uuid.NewString(), "Cement bag", "Works", "bag", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	lines := []models.PoLine{{ItemID: item.ID, Qty: 2, Price: 100_000}}

	po, err := p.CreatePurchaseOrder(ctx, v1, "Cement", "UGX", b.ID, "", nil, lines, "t", POContractLink{ContractID: ct.ID})
	if err != nil {
		t.Fatalf("PO against the contract: %v", err)
	}
	got, err := p.GetPurchaseOrder(ctx, po.ID)
	if err != nil || got.ContractID != ct.ID || got.CMContractID != "" {
		t.Fatalf("PO links = %q/%q, %v", got.ContractID, got.CMContractID, err)
	}

	// Another supplier, another currency: refused, and nothing is written.
	if _, err := p.CreatePurchaseOrder(ctx, v2, "Cement", "UGX", b.ID, "", nil, lines, "t", POContractLink{ContractID: ct.ID}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("other supplier err = %v", err)
	}
	if _, err := p.CreatePurchaseOrder(ctx, v1, "Cement", "USD", b.ID, "", nil, lines, "t", POContractLink{ContractID: ct.ID}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("other currency err = %v", err)
	}

	// The CM link on the supplier contract shows on its orders; the contract
	// counts what was ordered against it.
	linked, err := p.SetContractCMLink(ctx, ct.ID, "cm-1", "CT-001", "t")
	if err != nil || linked.CMContractNumber != "CT-001" || linked.POCount != 1 || linked.OrderedTotal != 200_000 {
		t.Fatalf("contract = %+v, %v", linked, err)
	}
	got, _ = p.GetPurchaseOrder(ctx, po.ID)
	if got.CMContractID != "cm-1" {
		t.Fatalf("PO cmContractId = %q, want the contract's", got.CMContractID)
	}
	// A CM contract named on the PO wins over the supplier contract's.
	got, err = p.LinkPOContract(ctx, po.ID, POContractLink{ContractID: ct.ID, CMContractID: "cm-2"}, "t")
	if err != nil || got.CMContractID != "cm-2" {
		t.Fatalf("own CM link = %q, %v", got.CMContractID, err)
	}

	// Out of term and closed contracts refuse new links.
	old, err := p.CreateContract(ctx, v1, "Old", day("2019-01-01"), day("2019-12-31"), 1, "UGX", "Active", 0, "", "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.LinkPOContract(ctx, po.ID, POContractLink{ContractID: old.ID}, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired term err = %v", err)
	}
	ended, err := p.CreateContract(ctx, v1, "Ended", nil, nil, 1, "UGX", "Terminated", 0, "", "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.LinkPOContract(ctx, po.ID, POContractLink{ContractID: ended.ID}, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminated err = %v", err)
	}

	// Clearing works; listing shows the links.
	if got, err = p.LinkPOContract(ctx, po.ID, POContractLink{}, "t"); err != nil || got.ContractID != "" || got.CMContractID != "" {
		t.Fatalf("clear = %+v, %v", got, err)
	}
	list, err := p.ListContracts(ctx, 50, 0, "Cement supply")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range list {
		if c.ID == ct.ID {
			found = true
			if c.CMContractID != "cm-1" || c.POCount != 0 {
				t.Fatalf("listed contract = %+v", c)
			}
		}
	}
	if !found {
		t.Fatal("contract not listed")
	}
}

// RepublishVendors re-sends the supplier master so a late joiner
// (contract-management's mirror) can fill its copy.
func TestRepublishVendors(t *testing.T) {
	p, ctx := outboxProcurement(t)
	v, err := p.CreateVendor(ctx, "Republish "+uuid.NewString()[:6], "", "Works", "", "r@x.test", "", "UG", "", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	var party string
	if err := p.pool.QueryRow(ctx, `SELECT COALESCE(party_id::text, '') FROM vendors WHERE id::text = $1`, v.ID).Scan(&party); err != nil || party == "" {
		t.Fatalf("vendor party = %q, %v", party, err)
	}
	before := len(outboxPayloads(t, p, ctx, "party.vendor.upserted", party))
	n, err := p.RepublishVendors(ctx)
	if err != nil || n < 1 {
		t.Fatalf("republish = %d, %v", n, err)
	}
	got := outboxPayloads(t, p, ctx, "party.vendor.upserted", party)
	if len(got) != before+1 || got[len(got)-1]["code"] != v.ID || got[len(got)-1]["email"] != "r@x.test" {
		t.Fatalf("republished = %v", got)
	}
}
