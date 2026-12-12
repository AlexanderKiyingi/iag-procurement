package repo

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestNormalizeApprovalTiers(t *testing.T) {
	got, err := NormalizeApprovalTiers([]ApprovalTier{
		{Label: "Director", MinAmount: 50_000_000, RequiredPerm: "procurement.approve_purchase_order_tier4"},
		{Label: "Supervisor", MinAmount: 0, RequiredPerm: "procurement.approve_purchase_order_tier1"},
		{MinAmount: 10_000_000, RequiredPerm: " procurement.approve_purchase_order_tier2 "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Label != "Supervisor" || got[1].Label != "Tier 2" || got[2].Label != "Director" {
		t.Fatalf("order/labels: %+v", got)
	}
	for i, tr := range got {
		if tr.Tier != i+1 {
			t.Fatalf("tier %d numbered %d", i+1, tr.Tier)
		}
	}
	if got[0].MaxAmount == nil || *got[0].MaxAmount != 10_000_000 || *got[1].MaxAmount != 50_000_000 || got[2].MaxAmount != nil {
		t.Fatalf("ceilings not derived from next floor: %+v", got)
	}
	if got[1].RequiredPerm != "procurement.approve_purchase_order_tier2" {
		t.Fatalf("perm not trimmed: %q", got[1].RequiredPerm)
	}

	for name, bad := range map[string][]ApprovalTier{
		"empty":           nil,
		"no zero band":    {{MinAmount: 1, RequiredPerm: "x"}},
		"duplicate floor": {{MinAmount: 0, RequiredPerm: "x"}, {MinAmount: 0, RequiredPerm: "y"}},
		"missing perm":    {{MinAmount: 0}},
	} {
		if _, err := NormalizeApprovalTiers(bad); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("%s: want ErrInvalidArgument, got %v", name, err)
		}
	}
}

// Amount-banded desks are refused as skippable by their data (min_amount > 0),
// not by their names: a chain an administrator builds with its own desk keys
// gets the same protection gm/ceo have.
func TestSkipRuleFollowsDeskDataNotNames(t *testing.T) {
	ctx, f := deskTestPool(t)
	chain := "scratch-" + uuid.NewString()
	desks := []DeskRow{
		{Desk: "intake", Label: "Intake", RolePatterns: []string{`\bclerk\b`}, RequiredPerm: "procurement.change_requisition", Skippable: true},
		{Desk: "director", Label: "Director", RolePatterns: []string{`\bdirector\b`}, MinAmount: 1_000_000, RequiredPerm: "procurement.approve_requisition_tier3", Skippable: true},
	}
	if _, err := f.p.ReplaceDeskChain(ctx, chain, desks); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("skippable amount-banded desk accepted: %v", err)
	}
	desks[1].Skippable = false
	if _, err := f.p.ReplaceDeskChain(ctx, chain, desks); err != nil {
		t.Fatalf("valid chain refused: %v", err)
	}
	t.Cleanup(func() { _ = f.p.DeleteDeskChain(ctx, chain) })
	sk, err := f.p.SkippableDesks(ctx)
	if err != nil || len(sk[chain]) != 1 || sk[chain][0] != "intake" {
		t.Fatalf("skippable for %s = %v %v", chain, sk[chain], err)
	}
	// A banded desk marked skippable directly in the table (bypassing the API)
	// is still never offered or accepted.
	if err := f.exec(ctx, `UPDATE requisition_approval_desks SET skippable = TRUE WHERE chain_key = $1 AND desk = 'director'`, chain); err != nil {
		t.Fatal(err)
	}
	sk, _ = f.p.SkippableDesks(ctx)
	if len(sk[chain]) != 1 {
		t.Fatalf("banded desk leaked into skippable list: %v", sk[chain])
	}
}

// The PO tier matrix is editable at runtime and the approve/reject gate reads
// its permissions from it.
func TestPOApprovalTiersAreEditable(t *testing.T) {
	ctx, f := deskTestPool(t)
	orig, err := f.p.ListApprovalTiersFor(ctx, "purchase-order")
	if err != nil || len(orig) == 0 {
		t.Fatalf("load tiers: %v %v", orig, err)
	}
	t.Cleanup(func() {
		if _, err := f.p.ReplaceApprovalTiers(ctx, "purchase-order", orig); err != nil {
			t.Errorf("restore tiers: %v", err)
		}
	})
	next := append(append([]ApprovalTier(nil), orig...), ApprovalTier{
		Label: "Board", MinAmount: 100_000_000, RequiredPerm: "procurement.approve_purchase_order_board",
	})
	got, err := f.p.ReplaceApprovalTiers(ctx, "purchase-order", next)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(orig)+1 || got[len(got)-1].RequiredPerm != "procurement.approve_purchase_order_board" {
		t.Fatalf("replaced = %+v", got)
	}
	perms, err := f.p.POApprovalPerms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range perms {
		found = found || p == "procurement.approve_purchase_order_board"
	}
	if !found {
		t.Fatalf("gate perms %v miss the new tier", perms)
	}
	if _, err := f.p.ReplaceApprovalTiers(ctx, "bogus", next); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unknown kind: %v", err)
	}
}
