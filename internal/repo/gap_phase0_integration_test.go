package repo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/outbox"
)

// Phase 0 of the procurement gap plan: payment writeback, PM/governance outcome
// routing, grn.posted payload and docNo. Requires TEST_DATABASE_URL.

func outboxProcurement(t *testing.T) (*Procurement, context.Context) {
	t.Helper()
	p, ctx := testProcurement(t)
	p.SetOutbox(outbox.NewStore(p.pool))
	return p, ctx
}

// outboxPayloads returns the data maps of outbox rows of eventType with key.
func outboxPayloads(t *testing.T, p *Procurement, ctx context.Context, eventType, key string) []map[string]any {
	t.Helper()
	rows, err := p.pool.Query(ctx, `
		SELECT payload FROM procurement_event_outbox WHERE event_type = $1 AND event_key = $2 ORDER BY id`, eventType, key)
	if err != nil {
		t.Fatalf("outbox: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var env struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		out = append(out, env.Data)
	}
	return out
}

func TestPaymentWritebackMatchesVendorAndAccumulates(t *testing.T) {
	p, ctx := testProcurement(t)
	vendorA, _, _, poID := receivingFixture(t, p, ctx, 100)
	vendorB, _, _, _ := receivingFixture(t, p, ctx, 100)
	no := "SUP-" + uuid.NewString()[:8]
	invA, err := p.CreateInvoice(ctx, vendorA, &poID, 100, "UGX", nil, &no, "", nil, InvoiceTax{}, "ap")
	if err != nil {
		t.Fatalf("invoice A: %v", err)
	}
	invB, err := p.CreateInvoice(ctx, vendorB, nil, 300, "UGX", nil, &no, "", nil, InvoiceTax{}, "ap")
	if err != nil {
		t.Fatalf("invoice B: %v", err)
	}
	if invA.DocNo != no {
		t.Fatalf("invoice docNo = %q, want %q", invA.DocNo, no)
	}
	read := func(id string) (status string, paid float64) {
		t.Helper()
		if err := p.pool.QueryRow(ctx, `SELECT status, amount_paid FROM invoices WHERE id = $1`, id).Scan(&status, &paid); err != nil {
			t.Fatal(err)
		}
		return
	}

	// Same supplier number on two vendors and no vendor named: ambiguous, refused.
	if err := p.RecordVendorPayment(ctx, VendorPayment{DocumentRef: no, PaymentRef: "PAY-" + uuid.NewString(), Amount: 50}); err != nil {
		t.Fatalf("ambiguous: %v", err)
	}
	if st, paid := read(invA.ID); paid != 0 || strings.EqualFold(st, "paid") {
		t.Fatalf("ambiguous payment was applied to A: %s %.2f", st, paid)
	}

	// Vendor-scoped partial payment → Part paid.
	ref1 := "PAY-" + uuid.NewString()
	if err := p.RecordVendorPayment(ctx, VendorPayment{DocumentRef: no, VendorRef: vendorB, PaymentRef: ref1, Amount: 100, Currency: "UGX"}); err != nil {
		t.Fatal(err)
	}
	if st, paid := read(invB.ID); st != "Part paid" || paid != 100 {
		t.Fatalf("after partial: %s %.2f, want Part paid 100", st, paid)
	}
	// Replay of the same payment ref changes nothing.
	if err := p.RecordVendorPayment(ctx, VendorPayment{DocumentRef: no, VendorRef: vendorB, PaymentRef: ref1, Amount: 100}); err != nil {
		t.Fatal(err)
	}
	if _, paid := read(invB.ID); paid != 100 {
		t.Fatalf("replay double-counted: %.2f", paid)
	}
	// The balance (matched by party id this time) → Paid.
	var party string
	if err := p.pool.QueryRow(ctx, `SELECT COALESCE(party_id::text,'') FROM vendors WHERE id = $1`, vendorB).Scan(&party); err != nil {
		t.Fatal(err)
	}
	vp := VendorPayment{DocumentRef: no, PartyID: party, PaymentRef: "PAY-" + uuid.NewString(), Amount: 200}
	if party == "" {
		vp = VendorPayment{DocumentRef: no, VendorRef: vendorB, PaymentRef: vp.PaymentRef, Amount: 200}
	}
	if err := p.RecordVendorPayment(ctx, vp); err != nil {
		t.Fatal(err)
	}
	if st, paid := read(invB.ID); st != "Paid" || paid != 300 {
		t.Fatalf("after balance: %s %.2f, want Paid 300", st, paid)
	}
	if st, _ := read(invA.ID); strings.EqualFold(st, "paid") {
		t.Fatalf("vendor A's invoice was touched")
	}
}

func TestGrnPostedCarriesReceivedLinesAndIsNotReEmitted(t *testing.T) {
	p, ctx := outboxProcurement(t)
	vendorID, itemID, _, poID := receivingFixture(t, p, ctx, 100)
	// The fixture PO has qty 1 @ 100; receive half of it.
	g, err := p.CreateGrn(ctx, vendorID, &poID, "receiver", "Posted", nil,
		[]models.GrnLine{{ItemID: itemID, Qty: 0.5, UnitPrice: 100}}, false, "", "Main", "", "tester")
	if err != nil {
		t.Fatalf("grn: %v", err)
	}
	if !strings.HasPrefix(g.DocNo, "GRN-") {
		t.Fatalf("grn docNo = %q", g.DocNo)
	}
	got := outboxPayloads(t, p, ctx, "procurement.grn.posted", g.ID)
	if len(got) != 1 {
		t.Fatalf("grn.posted rows = %d, want 1", len(got))
	}
	d := got[0]
	lines, _ := d["lines"].([]any)
	if len(lines) != 1 || lines[0].(map[string]any)["qty"].(float64) != 0.5 {
		t.Fatalf("lines = %v, want this GRN's qty 0.5", d["lines"])
	}
	if d["quantity"] != "0.5" || d["currency"] != BaseCurrency() || d["dept"] != "Ops" || d["costCenter"] != "Ops" {
		t.Fatalf("payload = %v", d)
	}
	// A notes edit on the posted receipt is not a new receipt.
	notes := "late paperwork"
	if _, err := p.UpdateGrn(ctx, g.ID, nil, nil, nil, nil, nil, nil, nil, nil, nil, &notes, "tester"); err != nil {
		t.Fatalf("notes edit: %v", err)
	}
	if n := len(outboxPayloads(t, p, ctx, "procurement.grn.posted", g.ID)); n != 1 {
		t.Fatalf("grn.posted re-emitted on a notes edit: %d rows", n)
	}
}

func TestImportedRequisitionOutcomesRouteToTheirOrigin(t *testing.T) {
	p, ctx := outboxProcurement(t)
	budget, err := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 100_000_000, "Ops", "t")
	if err != nil {
		t.Fatal(err)
	}
	all := func(string) bool { return true }

	// PM material request → procurement.purchase_requisition.approved.
	prID := "PR-2026-" + uuid.NewString()[:6]
	req, err := p.ImportPMRequisition(ctx, PMImport{
		PMID: prID, OwnerUserID: "owner-1", Kind: PMKindPurchase, Title: "Cement", Dept: "Ops",
		Requester: "pm@iag.local", Status: "Pending Approval", Total: 1000, Currency: "UGX", BudgetID: budget.ID,
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !numberedRequisition.MatchString(req.DocNo) {
		t.Fatalf("docNo = %q", req.DocNo)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, req.ID, "approver-"+uuid.NewString(), all, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	got := outboxPayloads(t, p, ctx, "procurement.purchase_requisition.approved", prID)
	if len(got) != 1 || got[0]["purchaseRequisitionId"] != prID || got[0]["workspaceOwnerUserId"] != "owner-1" {
		t.Fatalf("purchase_requisition.approved = %v", got)
	}
	if n := len(outboxPayloads(t, p, ctx, "procurement.requisition.approved", prID)); n != 0 {
		t.Fatalf("a PM material request also emitted the cash event")
	}

	// Governance import → procurement.governance_requisition.approved only.
	govRef := "GOV-" + uuid.NewString()[:6]
	gov, err := p.ImportPMRequisition(ctx, PMImport{
		PMID: govRef, Kind: PMKindGovernance, Title: "Tender", Dept: "Ops",
		Status: "Pending Approval", Total: 500, Currency: "UGX", BudgetID: budget.ID,
	})
	if err != nil {
		t.Fatalf("gov import: %v", err)
	}
	if _, _, err := p.ApproveRequisitionTier(ctx, gov.ID, "approver-"+uuid.NewString(), all, ""); err != nil {
		t.Fatalf("gov approve: %v", err)
	}
	g := outboxPayloads(t, p, ctx, "procurement.governance_requisition.approved", govRef)
	if len(g) != 1 || g[0]["requisitionRef"] != govRef || g[0]["procurementRequisitionId"] != gov.ID || g[0]["procurementDocNo"] != gov.DocNo {
		t.Fatalf("governance_requisition.approved = %v", g)
	}
	var generic int
	if err := p.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM procurement_event_outbox
		WHERE event_type LIKE 'procurement.requisition.%' AND (event_key = $1 OR event_key = $2)`, govRef, gov.ID).Scan(&generic); err != nil {
		t.Fatal(err)
	}
	if generic != 0 {
		t.Fatalf("governance import emitted %d procurement.requisition.* events", generic)
	}

	// A governance import with no budget is stored, not dropped.
	nb, err := p.ImportPMRequisition(ctx, PMImport{
		PMID: "GOV-" + uuid.NewString()[:6], Kind: PMKindGovernance, Title: "Unbudgeted", Dept: "Nowhere",
		Status: "Pending Approval", Total: 5, Currency: "UGX",
	})
	if err != nil || nb.BudgetID != "" {
		t.Fatalf("unbudgeted governance import: %+v %v", nb, err)
	}
}
