package repo

import (
	"testing"
	"time"
)

func TestDerivePeriodEnd(t *testing.T) {
	pe, ok := DerivePeriodEnd("2026-01")
	if !ok || pe != time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("2026-01: got %v ok=%v", pe, ok)
	}
	pe, ok = DerivePeriodEnd("2026-02")
	if !ok || pe != time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("2026-02: got %v ok=%v", pe, ok)
	}
	pe, ok = DerivePeriodEnd("FY2026")
	if !ok || pe != time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("FY2026: got %v ok=%v", pe, ok)
	}
	if _, ok := DerivePeriodEnd("Q1-2026"); ok {
		t.Fatal("unknown label should fail")
	}
}

func TestNextPeriodLabel(t *testing.T) {
	if got, ok := NextPeriodLabel("2026-12"); !ok || got != "2027-01" {
		t.Fatalf("2026-12 → %q ok=%v", got, ok)
	}
	if got, ok := NextPeriodLabel("FY2026"); !ok || got != "FY2027" {
		t.Fatalf("FY2026 → %q ok=%v", got, ok)
	}
}

func TestRewriteFINPeriodCode(t *testing.T) {
	code := "FIN:00000000-0000-0000-0000-000000000001:2026-01:5100:PROD"
	got := RewriteFINPeriodCode(code, "2026-01", "2026-02")
	want := "FIN:00000000-0000-0000-0000-000000000001:2026-02:5100:PROD"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	legacy := "4100 — Raw Materials"
	if RewriteFINPeriodCode(legacy, "FY2026", "FY2027") != legacy {
		t.Fatal("legacy codes should be unchanged by FIN rewrite")
	}
}
