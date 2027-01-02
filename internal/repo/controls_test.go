package repo

import (
	"reflect"
	"testing"
)

func TestControlsDefaultsAndEnvironment(t *testing.T) {
	for _, k := range []string{"PROCUREMENT_ENFORCE_CONTRACT_LIMITS", "PROCUREMENT_ENFORCE_MIN_QUOTES", "PROCUREMENT_ENFORCE_REQUISITION_OVERAGE",
		"PROCUREMENT_MIN_QUOTES", "PROCUREMENT_MIN_QUOTES_FROM", "PROCUREMENT_REQUISITION_OVERAGE_PCT", "PROCUREMENT_CONTRACT_REMIND_DAYS"} {
		t.Setenv(k, "")
	}
	c := ControlsFromEnv()
	// Decisions E6 and E7: 3 quotes from UGX 5M, 10% over a requisition,
	// reminders at 60 and 30 days; every refusal off until switched on.
	want := Controls{MinQuotes: 3, MinQuotesFrom: 5_000_000, RequisitionOveragePct: 10, ContractRemindDays: []int{60, 30}, CEOInvoiceFrom: 20_000_000, PettyCashLimit: 500_000}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("defaults = %+v", c)
	}
	t.Setenv("PROCUREMENT_ENFORCE_MIN_QUOTES", "true")
	t.Setenv("PROCUREMENT_MIN_QUOTES", "2")
	t.Setenv("PROCUREMENT_MIN_QUOTES_FROM", "1000000")
	t.Setenv("PROCUREMENT_REQUISITION_OVERAGE_PCT", "0")
	t.Setenv("PROCUREMENT_CONTRACT_REMIND_DAYS", "90, 30,x")
	c = ControlsFromEnv()
	if !c.EnforceMinQuotes || c.MinQuotes != 2 || c.MinQuotesFrom != 1_000_000 || c.RequisitionOveragePct != 0 || !reflect.DeepEqual(c.ContractRemindDays, []int{90, 30}) || c.EnforceContractLimits {
		t.Fatalf("from env = %+v", c)
	}
}
