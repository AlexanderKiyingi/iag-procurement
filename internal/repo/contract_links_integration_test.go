package repo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
)

// Database-backed coverage for migration 048: a governance requisition keeps
// its PM project, records the contract it was converted into, and can no
// longer be ordered here. Requires TEST_DATABASE_URL.
func TestGovernanceRequisitionConvertedToContract(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	p.SetApprovalThreshold(1_000_000_000)
	dept := uniqueDept()
	b, err := p.CreateBudget(ctx, "CL-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	if err != nil {
		t.Fatal(err)
	}
	ref := "GOV-" + uuid.NewString()[:8]
	title := "Borehole " + uuid.NewString()[:8]
	req, err := p.ImportPMRequisition(ctx, PMImport{
		PMID: ref, Kind: PMKindGovernance, Title: title, Dept: dept,
		Status: "Pending Approval", Total: 50_000, Currency: "UGX", BudgetID: b.ID, PMProjectID: "PRJ-42",
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	all := func(string) bool { return true }
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "approver-"+uuid.NewString(), all, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	vendor, err := p.CreateVendor(ctx, "CL vendor "+uuid.NewString()[:6], "", "Works", "", "", "", "UG", "", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.RecordGovernanceConversion(ctx, GovernanceConversion{RequisitionRef: "GOV-missing-" + uuid.NewString()[:6], ContractID: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown ref err = %v, want ErrNotFound", err)
	}
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	id, err := p.RecordGovernanceConversion(ctx, GovernanceConversion{
		RequisitionRef: ref, ContractID: "c-1", ContractNumber: "CT-001", PMProjectID: "PRJ-other", At: at,
	})
	if err != nil || id != req.ID {
		t.Fatalf("convert = %q, %v", id, err)
	}
	// A redelivery with other values changes nothing.
	if _, err := p.RecordGovernanceConversion(ctx, GovernanceConversion{RequisitionRef: ref, ContractID: "c-2", ContractNumber: "CT-002", At: at.Add(time.Hour)}); err != nil {
		t.Fatalf("repeat: %v", err)
	}

	got := findRequisition(t, p, title, req.ID)
	if got.PMProjectID != "PRJ-42" || got.ContractID != "c-1" || got.ContractNumber != "CT-001" || got.ConvertedToContractAt != "2026-12-12T10:00:00Z" {
		t.Fatalf("requisition = project %q contract %q/%q at %q", got.PMProjectID, got.ContractID, got.ContractNumber, got.ConvertedToContractAt)
	}

	if _, err := p.CreatePurchaseOrder(ctx, vendor.ID, "PO", "UGX", b.ID, req.ID, nil,
		[]models.PoLine{{Description: "Survey", Qty: 1, Price: 50_000}}, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("PO on converted request err = %v, want ErrConflict", err)
	}
	if _, err := p.CreateRfq(ctx, RfqInput{Title: "RFQ", RequisitionID: req.ID, Invited: []string{vendor.ID}}, "t"); !errors.Is(err, ErrConflict) {
		t.Fatalf("RFQ on converted request err = %v, want ErrConflict", err)
	}
}

func findRequisition(t *testing.T, p *Procurement, q, id string) models.Requisition {
	t.Helper()
	list, err := p.ListRequisitions(context.Background(), 50, 0, q)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("requisition %s not listed", id)
	return models.Requisition{}
}
