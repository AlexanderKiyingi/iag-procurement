package consumer

import (
	"encoding/json"
	"testing"
	"time"
)

func TestParseGovContract(t *testing.T) {
	raw := json.RawMessage(`{"contractId":"GCT-1","number":"IAG/WRK/2026/001","name":"Wall","contractor":"Matovu",
		"partyId":"p-1","startDate":"2026-01-05","endDate":"","value":50000000,"currency":"UGX","otherValues":{},
		"status":"Active","updatedAt":"2026-12-16T09:00:00.000000Z"}`)
	in, ok := parseGovContract(raw)
	if !ok || in.ContractID != "GCT-1" || in.Value != 50_000_000 || in.PartyID != "p-1" || in.Status != "Active" ||
		!in.UpdatedAt.Equal(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("parsed = %+v, %v", in, ok)
	}
	if _, ok := parseGovContract(json.RawMessage(`{"number":"X"}`)); ok {
		t.Fatal("an event without a contract id must be refused")
	}
}
