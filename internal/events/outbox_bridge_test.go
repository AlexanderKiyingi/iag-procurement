package events

import (
	"encoding/json"
	"testing"
)

func TestBuildGovernanceRequisitionOutcome(t *testing.T) {
	key, body, err := BuildGovernanceRequisitionOutcome(TypeGovernanceRequisitionRejected, "GOV-1", "uuid-1", "PR-2026-ab", "gm@iag", "over budget", "b-1")
	if err != nil {
		t.Fatal(err)
	}
	if key != "GOV-1" {
		t.Fatalf("key = %q", key)
	}
	var env struct {
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"requisitionRef": "GOV-1", "procurementRequisitionId": "uuid-1", "procurementDocNo": "PR-2026-ab",
		"rejectedBy": "gm@iag", "reason": "over budget", "budgetId": "b-1"}
	if env.Type != "procurement.governance_requisition.rejected" {
		t.Fatalf("type = %q", env.Type)
	}
	for k, v := range want {
		if env.Data[k] != v {
			t.Errorf("%s = %v, want %v", k, env.Data[k], v)
		}
	}
	if _, ok := env.Data["rejectedAt"]; !ok {
		t.Error("rejectedAt missing")
	}
	if _, ok := env.Data["approvedBy"]; ok {
		t.Error("approvedBy on a rejection")
	}
}

func TestBuildPurchaseRequisitionOutcomeAndGrnPosted(t *testing.T) {
	_, body, _ := BuildPurchaseRequisitionOutcome(TypePurchaseRequisitionApproved, "uuid-1", "PR-2026-0001", "owner", "a@b", "b")
	var env struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &env)
	if env.Data["purchaseRequisitionId"] != "PR-2026-0001" || env.Data["workspaceOwnerUserId"] != "owner" || env.Data["approvedBy"] != "a@b" {
		t.Fatalf("purchase outcome = %v", env.Data)
	}
	_, body, _ = BuildGrnPosted(GrnPosted{GrnID: "g", PoID: "p", Currency: "USD", Dept: "PROD", Quantity: "4",
		Lines: []GrnPostedLine{{SKU: "S", Qty: 4, UOM: "kg", UnitPrice: 2}}})
	_ = json.Unmarshal(body, &env)
	for k, v := range map[string]any{"grn_id": "g", "po_id": "p", "currency": "USD", "dept": "PROD", "costCenter": "PROD", "quantity": "4"} {
		if env.Data[k] != v {
			t.Errorf("%s = %v, want %v", k, env.Data[k], v)
		}
	}
}

// A line linked to a finance item carries its id; an unlinked line (a
// service, or not linked yet) sends none.
func TestBuildGrnPostedLineFinanceItemID(t *testing.T) {
	_, body, err := BuildGrnPosted(GrnPosted{GrnID: "g", PoID: "p", Lines: []GrnPostedLine{
		{FinanceItemID: "6f1c2d3e-0000-4000-8000-000000000001", SKU: "FLT-OIL", Qty: 2, UOM: "l"},
		{SKU: "SVC-TOW", Qty: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Data struct {
			Lines []map[string]any `json:"lines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Lines) != 2 {
		t.Fatalf("lines = %v", env.Data.Lines)
	}
	if got := env.Data.Lines[0]["finance_item_id"]; got != "6f1c2d3e-0000-4000-8000-000000000001" {
		t.Errorf("linked line finance_item_id = %v", got)
	}
	if _, ok := env.Data.Lines[1]["finance_item_id"]; ok {
		t.Errorf("unlinked line sent finance_item_id: %v", env.Data.Lines[1])
	}
}

// Each line says whether its value went to stock or to expense; a line whose
// side is not known says nothing.
func TestBuildGrnPostedLineStockable(t *testing.T) {
	yes, no := true, false
	_, body, err := BuildGrnPosted(GrnPosted{GrnID: "g", PoID: "p", Lines: []GrnPostedLine{
		{SKU: "A", Qty: 1, Stockable: &yes}, {SKU: "B", Qty: 1, Stockable: &no}, {SKU: "C", Qty: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Data struct {
			Lines []map[string]any `json:"lines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	if a, b := env.Data.Lines[0]["stockable"], env.Data.Lines[1]["stockable"]; a != true || b != false {
		t.Errorf("stockable = %v, %v; want true, false", a, b)
	}
	if v, ok := env.Data.Lines[2]["stockable"]; ok {
		t.Errorf("unknown line sent stockable = %v", v)
	}
}
