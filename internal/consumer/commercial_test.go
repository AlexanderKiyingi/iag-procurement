package consumer

import "testing"

func TestMapPMUrgency(t *testing.T) {
	if mapPMUrgency("high") != "High" || mapPMUrgency("low") != "Low" || mapPMUrgency("") != "Medium" {
		t.Fatal("urgency mapping")
	}
}

func TestMapPMStatus(t *testing.T) {
	// D3: an upstream approval lands Pending Approval; procurement re-approves.
	if mapPMStatus("approved") != "Pending Approval" || mapPMStatus("draft") != "Draft" || mapPMStatus("submitted") != "Pending Approval" {
		t.Fatal("status mapping")
	}
	if u := pmUpstream("Approved", "12", "2026-12-10T00:00:00Z"); u == nil || u.System != "project-management" || u.Ref != "12" {
		t.Fatalf("upstream = %+v", u)
	}
	if pmUpstream("submitted", "12", "") != nil {
		t.Fatal("a pending PM request has no upstream approval")
	}
}
